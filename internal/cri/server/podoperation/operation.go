/*
Copyright The containerd Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package podoperation fences caller-identified checkpoint and restore work.
package podoperation

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/containerd/errdefs"
)

// These values are persisted in the operation journal.
const (
	Checkpoint int32 = 1
	Restore    int32 = 2
)

var (
	ErrDuplicate = fmt.Errorf("pod operation identity is already reserved: %w", errdefs.ErrAlreadyExists)
	ErrCanceled  = errors.New("pod operation was cancelled")
	ErrActive    = errors.New("pod operation is already active")
	ErrMismatch  = errors.New("pod operation ID was reused with a different request")
	ErrUncertain = errors.New("pod operation has unresolved child work")
)

// CheckpointOutput identifies a CRI-owned staging directory across daemon restarts.
type CheckpointOutput struct {
	Path        string `json:"path"`
	Device      uint64 `json:"device"`
	ParentInode uint64 `json:"parentInode"`
	StageName   string `json:"stageName"`
	StageInode  uint64 `json:"stageInode,omitempty"`
}

type Record struct {
	// Older records can contain caller-supplied IDs and retain their replay fences.
	RuntimeAssignedID bool              `json:"runtimeAssignedID,omitempty"`
	Output            *CheckpointOutput `json:"output,omitempty"`
	Version           int               `json:"version"`
	ID                string            `json:"id"`
	Kind              int32             `json:"kind"`
	Fingerprint       string            `json:"fingerprint,omitempty"`
	Metadata          string            `json:"metadata,omitempty"`
	ReservationID     string            `json:"reservationID,omitempty"`
	BootID            string            `json:"bootID"`
	Canceled          bool              `json:"canceled,omitempty"`
	Active            bool              `json:"active,omitempty"`
	Uncertain         bool              `json:"uncertain,omitempty"`
	ChildWork         int               `json:"childWork,omitempty"`
	Settled           bool              `json:"settled,omitempty"`
	BackendQuiesced   bool              `json:"backendQuiesced,omitempty"`
	BackendSettled    bool              `json:"backendCanceled,omitempty"`
	CleanupRequested  bool              `json:"cleanupRequested,omitempty"`
	Response          []byte            `json:"response,omitempty"`
	Succeeded         bool              `json:"succeeded,omitempty"`
	ResourceID        string            `json:"resourceID,omitempty"`
	OwnerPID          int               `json:"ownerPID,omitempty"`
	OwnerStart        string            `json:"ownerStart,omitempty"`
	BackendNotStarted bool              `json:"backendNotStarted,omitempty"`
	MayHaveEffects    bool              `json:"mayHaveEffects,omitempty"`
	Backend           string            `json:"backend,omitempty"`
}

// QuiesceOnly reports whether ordinary Pod teardown owns the remaining work.
// A failed capture with a private output directory still needs full cleanup.
func (r Record) QuiesceOnly() bool {
	return r.Canceled && !r.CleanupRequested && (r.Output == nil || r.Succeeded)
}

// A successful capture has published its output and joined its native work.
// A restore still owns the prepared tasks until sandbox teardown.
func (r Record) completedCapture() bool {
	return r.Kind == Checkpoint && r.RuntimeAssignedID && r.Succeeded && !r.Active && !r.Uncertain && r.ChildWork == 0 &&
		(!r.Canceled || (!r.CleanupRequested && r.BackendSettled))
}

type entry struct {
	mu              sync.Mutex
	record          Record
	cancel          context.CancelFunc
	done            chan struct{}
	cleaning        chan struct{}
	cleanupCancel   context.CancelFunc
	cleanupMode     finishMode
	backendDone     chan struct{}
	attached        int
	attachedCancels map[uint64]context.CancelFunc
	nextAttach      uint64
}

const maxJournalRecords = 1024
const maxJournalRecordSize = 1 << 20

// Manager tracks Pod operations and their durable cleanup state.
type Manager struct {
	identities        map[string]bool // true if a settled, runtime-assigned ID may be reclaimed
	dir               string
	bootID            string
	ownerStart        string
	mu                sync.Mutex
	entries           map[string]*entry
	admission         sync.Mutex
	targets           map[string]string
	recovery          []Record
	recoveryErr       error
	unreadable        map[string]error
	blockedResources  map[string]error
	unknownCheckpoint error

	resources    map[string]map[string]Record
	retired      map[string]bool
	resourceWork map[string]*resourceEntry
}

type work struct {
	manager *Manager
	entry   *entry
	cleanup bool
	// Active ancestors belong to this caller rather than unresolved sibling work.
	joined int
}
type workKey struct{}

type beforeEffectsError struct{ error }

func (e beforeEffectsError) Unwrap() error { return e.error }

// BeforeEffects identifies a local rejection before any task request was sent.
// It lets an attached caller release its admission without abandoning the Pod.
func BeforeEffects(ctx context.Context, err error) error {
	if w, _ := ctx.Value(workKey{}).(*work); err != nil && w != nil && !w.cleanup {
		return beforeEffectsError{err}
	}
	return err
}

func CleanupOwns(ctx context.Context, kind int32, id string) bool {
	w, _ := ctx.Value(workKey{}).(*work)
	return w != nil && w.cleanup && w.entry.record.Kind == kind && w.entry.record.ID == id
}

func New(dir, bootID string) (*Manager, error) {
	if !filepath.IsAbs(dir) {
		return nil, errors.New("pod operation state path must be absolute")
	}
	if bootID == "" {
		return nil, errors.New("kernel boot ID is required for Pod operation recovery")
	}
	if err := ensureDirectory(dir); err != nil {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0022 != 0 {
		return nil, errors.New("pod operation state path must be a real directory writable only by its owner")
	}
	start, err := processStart(os.Getpid())
	if err != nil {
		return nil, err
	}
	m := &Manager{dir: dir, bootID: bootID, ownerStart: start, entries: make(map[string]*entry), targets: make(map[string]string), resources: make(map[string]map[string]Record), retired: make(map[string]bool), resourceWork: make(map[string]*resourceEntry)}
	m.identities = make(map[string]bool)
	files, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, file := range files {
		if file.IsDir() || !strings.HasSuffix(file.Name(), ".json") {
			continue
		}
		name := file.Name()
		record, err := readRecord(dir, name)
		if err != nil {
			err = fmt.Errorf("read Pod operation %s: %w", name, err)
			if m.unreadable == nil {
				m.unreadable = make(map[string]error)
				m.blockedResources = make(map[string]error)
			}
			m.unreadable[name] = err
			m.identities[name] = false
			m.recoveryErr = errors.Join(m.recoveryErr, err)
			if expected, _ := key(record.Kind, record.ID); expected == name && record.ResourceID != "" {
				m.blockedResources[record.ResourceID] = err
			} else if isCheckpointRecordName(name) {
				// A capture has no restore ID on its source sandbox. Without
				// its resource ID any sandbox present at restart may own it.
				m.unknownCheckpoint = err
			}
			continue
		}
		m.identities[name] = record.RuntimeAssignedID && record.Settled
		if record.completedCapture() {
			m.identities[name] = true
			continue
		}
		quiesced := record.QuiesceOnly() && (record.BackendQuiesced || record.BackendSettled)
		if !record.Settled && record.Fingerprint != "" && !quiesced && (record.Canceled || record.Active || record.Uncertain || !record.Succeeded) {
			m.recovery = append(m.recovery, record)
		}
		if record.ResourceID != "" && !record.Settled {
			m.indexResource(record, name)
		}
		if record.Metadata != "" && !record.Settled {
			if previous, exists := m.targets[record.Metadata]; exists && previous != name {
				return nil, errors.New("multiple Pod operations own the same sandbox metadata")
			}
			m.targets[record.Metadata] = name
		}
	}
	return m, nil
}

func isCheckpointRecordName(name string) bool {
	digest, ok := strings.CutPrefix(name, strconv.Itoa(int(Checkpoint))+"-")
	digest = strings.TrimSuffix(digest, ".json")
	if !ok || len(digest) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(digest)
	return err == nil
}

func ensureDirectory(dir string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	// An earlier mkdir may have succeeded before its parent sync failed.
	for current := filepath.Clean(dir); ; current = filepath.Dir(current) {
		directory, err := os.Open(current)
		if err != nil {
			return err
		}
		if err := errors.Join(directory.Sync(), directory.Close()); err != nil {
			return err
		}
		if filepath.Dir(current) == current {
			return nil
		}
	}
}

func processStart(pid int) (string, error) {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return "", err
	}
	end := strings.LastIndexByte(string(data), ')')
	if end < 0 {
		return "", errors.New("invalid process identity")
	}
	fields := strings.Fields(string(data)[end+1:])
	if len(fields) < 20 {
		return "", errors.New("incomplete process identity")
	}
	return fields[19], nil
}

func ownerGone(r Record) bool {
	if r.OwnerPID <= 0 || r.OwnerStart == "" {
		return false
	}
	start, err := processStart(r.OwnerPID)
	return os.IsNotExist(err) || (err == nil && start != r.OwnerStart)
}

func recoverable(r Record, bootID string) bool {
	if r.BootID != bootID {
		return true
	}
	if r.Uncertain {
		return false
	}
	return !r.Active || ownerGone(r)
}

func key(kind int32, id string) (string, error) {
	if (kind != 1 && kind != 2) || id == "" || len(id) > 256 {
		return "", errors.New("valid Pod operation kind and ID are required")
	}
	sum := sha256.Sum256([]byte(id))
	return fmt.Sprintf("%d-%s.json", kind, hex.EncodeToString(sum[:])), nil
}

// reserveJournalSlot runs under m.mu. Delayed runtime requests are fenced
// by the backend. The CRI client cannot resubmit a runtime-assigned ID.
func (m *Manager) reserveJournalSlot() error {
	if len(m.identities) < maxJournalRecords {
		return nil
	}
	for name, reclaimable := range m.identities {
		if !reclaimable || m.entries[name] != nil {
			continue
		}
		if err := os.Remove(filepath.Join(m.dir, name)); err != nil && !os.IsNotExist(err) {
			return err
		}
		delete(m.identities, name)
		return nil
	}
	return errors.New("pod operation journal capacity reached; active operations and existing replay fences must be retained")
}

func (m *Manager) load(kind int32, id string) (*entry, error) {
	name, err := key(kind, id)
	if err != nil {
		return nil, err
	}
	if err := m.unreadable[name]; err != nil {
		return nil, err
	}
	m.mu.Lock()
	e := m.entries[name]
	if e == nil {
		if _, known := m.identities[name]; !known {
			if err := m.reserveJournalSlot(); err != nil {
				m.mu.Unlock()
				return nil, err
			}
			m.identities[name] = false
		}
		e = &entry{}
		m.entries[name] = e
	}
	m.mu.Unlock()
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.record.Version != 0 {
		return e, nil
	}
	r, err := Read(m.dir, kind, id)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	if os.IsNotExist(err) {
		r = Record{Version: 1, ID: id, Kind: kind, BootID: m.bootID}
	}
	e.record = r
	if !r.BackendQuiesced && !r.BackendSettled {
		e.backendDone = make(chan struct{})
	}
	return e, nil
}

func Read(dir string, kind int32, id string) (Record, error) {
	name, err := key(kind, id)
	if err != nil {
		return Record{}, err
	}
	r, err := readRecord(dir, name)
	if err == nil && (r.ID != id || r.Kind != kind) {
		return r, ErrMismatch
	}
	return r, err
}

func readRecord(dir, name string) (Record, error) {
	path := filepath.Join(dir, name)
	info, err := os.Lstat(path)
	if err != nil {
		return Record{}, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxJournalRecordSize {
		return Record{}, errors.New("pod operation record must be a bounded regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return Record{}, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxJournalRecordSize+1))
	if err != nil {
		return Record{}, err
	}
	if len(data) > maxJournalRecordSize {
		return Record{}, errors.New("pod operation record exceeds size limit")
	}
	var r Record
	if err := json.Unmarshal(data, &r); err != nil {
		return r, err
	}
	expected, err := key(r.Kind, r.ID)
	if err != nil || expected != name {
		return r, errors.New("invalid Pod operation record filename")
	}
	if r.Fingerprint == "" && !r.Canceled && (r.Active || r.Succeeded || r.Uncertain || r.MayHaveEffects || r.ResourceID != "" || r.Backend != "" || r.Metadata != "" || r.ReservationID != "") {
		return r, errors.New("pod operation effects have no admission record")
	}
	if r.Version != 1 || r.BootID == "" || r.ChildWork < 0 || (r.ChildWork > 0 && !r.Uncertain) || (r.Active && (r.OwnerPID <= 0 || r.OwnerStart == "")) || (r.Settled && (!r.Canceled || r.Active || r.Uncertain)) {
		return r, errors.New("invalid Pod operation record")
	}
	if r.Canceled && r.CleanupRequested && r.Settled && !r.BackendSettled && (r.MayHaveEffects || r.ResourceID != "") {
		// Effectful cancellation requires its explicit native acknowledgment.
		r.Settled = false
	}

	return r, nil
}

func (m *Manager) save(e *entry) error {
	name, err := key(e.record.Kind, e.record.ID)
	if err != nil {
		return err
	}
	data, err := json.Marshal(&e.record)
	if err != nil {
		return err
	}
	if len(data) > maxJournalRecordSize {
		return errors.New("pod operation record exceeds size limit")
	}

	f, err := os.CreateTemp(m.dir, ".operation-")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = os.Rename(tmp, filepath.Join(m.dir, name)); err != nil {
		return err
	}
	d, err := os.Open(m.dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// Run records admission before invoking work. A failed call is never replayed.
func (m *Manager) Run(ctx context.Context, kind int32, id, fingerprint string, fn func(context.Context) ([]byte, error)) ([]byte, error) {
	return m.RunWithMetadata(ctx, kind, id, fingerprint, "", fn)
}

// RunWithMetadata reserves sandbox identity in the same admission decision as
// the operation journal, so a second ID cannot replace the first restore.
func (m *Manager) RunWithMetadata(ctx context.Context, kind int32, id, fingerprint, metadata string, fn func(context.Context) ([]byte, error)) ([]byte, error) {
	if m.recoveryErr != nil {
		return nil, m.recoveryErr
	}
	if fingerprint == "" {
		return nil, fmt.Errorf("pod operation request fingerprint is required: %w", errdefs.ErrInvalidArgument)
	}
	m.admission.Lock()
	if err := ctx.Err(); err != nil {
		m.admission.Unlock()
		return nil, err
	}
	if metadata != "" {
		if _, exists := m.targets[metadata]; exists {
			m.admission.Unlock()
			return nil, ErrDuplicate
		}
	}
	e, err := m.load(kind, id)
	if err != nil {
		m.admission.Unlock()
		return nil, err
	}
	e.mu.Lock()
	if e.record.Canceled || e.record.Fingerprint != "" {
		if e.record.completedCapture() {
			m.forgetSettled(e)
		}
		e.mu.Unlock()
		m.admission.Unlock()
		return nil, ErrDuplicate
	}
	name, err := key(kind, id)
	if err != nil {
		e.mu.Unlock()
		m.admission.Unlock()
		return nil, err
	}
	e.record.RuntimeAssignedID = true
	e.record.Metadata = metadata
	e.record.Fingerprint = fingerprint
	e.record.Active = true
	e.record.BootID = m.bootID
	e.record.OwnerPID = os.Getpid()
	e.record.OwnerStart = m.ownerStart
	opCtx, cancel := context.WithCancel(ctx)
	e.cancel = cancel
	e.done = make(chan struct{})
	// Rename may succeed before directory fsync reports an error. Retain the
	// reservation on every persistence failure until explicit settlement.
	if metadata != "" {
		m.targets[metadata] = name
	}
	if err = m.save(e); err != nil {
		cancel()
		e.record.Active = false
		e.cancel = nil
		e.done = nil
		e.mu.Unlock()
		m.admission.Unlock()
		return nil, err
	}
	e.mu.Unlock()
	m.admission.Unlock()
	defer cancel()
	completed := false
	defer func() {
		if completed {
			return
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		e.record.Uncertain = true
		e.record.Active = false
		_ = m.save(e)
		e.cancel = nil
		close(e.done)
		e.done = nil
	}()
	response, runErr := fn(context.WithValue(opCtx, workKey{}, &work{manager: m, entry: e}))
	e.mu.Lock()
	if runErr == nil && opCtx.Err() != nil {
		runErr = opCtx.Err()
	}
	e.record.Active = false
	if e.record.Uncertain || e.record.ChildWork != 0 {
		runErr = errors.Join(runErr, ErrUncertain)
	}
	if runErr == nil {
		e.record.Response = append([]byte(nil), response...)
		e.record.Succeeded = true
	}
	persistErr := m.save(e)
	if persistErr != nil {
		e.record.Uncertain = true
	}
	e.cancel = nil
	close(e.done)
	e.done = nil
	completed = true
	if persistErr == nil && e.record.completedCapture() {
		m.forgetSettled(e)
	}
	e.mu.Unlock()
	return response, errors.Join(runErr, persistErr)
}

type finishMode uint8

const (
	quiesceBackend finishMode = iota
	cancelBackend
	cancelOperation
)

// Cancel writes its fence before waiting. Cleanup owns the operation after its
// original worker has returned; a second caller waits for that cleanup owner.
func (m *Manager) Cancel(ctx context.Context, kind int32, id string, cleanup func(context.Context, Record) error) error {
	return m.finish(ctx, kind, id, cancelOperation, cleanup)
}

// Quiesce preserves stopped metadata while fencing and joining its native work.
func (m *Manager) Quiesce(ctx context.Context, kind int32, id string, quiesce func(context.Context, Record) error) error {
	return m.finish(ctx, kind, id, quiesceBackend, quiesce)
}

// CancelBackend joins destructive native cleanup while retaining CRI metadata.
func (m *Manager) CancelBackend(ctx context.Context, kind int32, id string, cleanup func(context.Context, Record) error) error {
	return m.finish(ctx, kind, id, cancelBackend, cleanup)
}

func (m *Manager) finish(ctx context.Context, kind int32, id string, mode finishMode, cleanup func(context.Context, Record) error) error {
	e, err := m.load(kind, id)
	if err != nil {
		return err
	}
	for {
		e.mu.Lock()
		if e.record.completedCapture() {
			m.forgetSettled(e)
			e.mu.Unlock()
			return nil
		}
		e.record.Canceled = true
		e.record.CleanupRequested = e.record.CleanupRequested || mode == cancelOperation
		if err = m.save(e); err != nil {
			e.mu.Unlock()
			return err
		}
		if e.record.Settled {
			record := e.record
			m.forgetSettled(e)
			e.mu.Unlock()
			m.releaseMetadata(record)
			return nil
		}
		if (mode != cancelOperation && e.record.BackendSettled) || (mode == quiesceBackend && e.record.BackendQuiesced) {
			e.mu.Unlock()
			return nil
		}
		if e.cancel != nil {
			e.cancel()
		}
		for _, cancel := range e.attachedCancels {
			cancel()
		}
		if mode != quiesceBackend && e.cleaning != nil && e.cleanupMode == quiesceBackend && e.cleanupCancel != nil {
			// Escalation must release a quiesce RPC that is waiting for native
			// work which only destructive cancellation can abort.
			e.cleanupCancel()
		}
		wait := e.done
		if wait == nil {
			wait = e.cleaning
		}
		if wait != nil {
			var backendDone <-chan struct{}
			if mode == quiesceBackend {
				backendDone = e.backendDone
			}
			e.mu.Unlock()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-wait:
				continue
			case <-backendDone:
				continue
			}
		}
		if e.record.Active && e.record.BootID == m.bootID && !ownerGone(e.record) {
			e.mu.Unlock()
			return ErrUncertain
		}
		// Local waiters have joined. Only the backend's positive settlement
		// can resolve a transport error or work surviving daemon restart.
		priorChildren := e.record.ChildWork
		e.record.Active = false
		e.record.BootID = m.bootID
		e.record.OwnerPID = os.Getpid()
		e.record.OwnerStart = m.ownerStart
		e.record.Active = true
		if err = m.save(e); err != nil {
			e.mu.Unlock()
			return err
		}
		e.cleaning = make(chan struct{})
		cleanupCtx, cleanupCancel := context.WithCancel(ctx)
		defer cleanupCancel()
		e.cleanupCancel, e.cleanupMode = cleanupCancel, mode
		record := e.record
		e.mu.Unlock()
		cleanupErr := m.cleanup(cleanupCtx, e, record, cleanup)
		cleanupCancel()
		e.mu.Lock()
		e.record.Active = false
		if cleanupErr == nil && ctx.Err() == nil && e.record.ChildWork == priorChildren {
			e.record.ChildWork = 0
			e.record.Uncertain = false
			e.record.BackendQuiesced = true
			if mode != quiesceBackend {
				e.record.BackendSettled = true
			}
			if mode == cancelOperation {
				e.record.Settled = true
			}
		} else if cleanupErr == nil {
			cleanupErr = errors.Join(ctx.Err(), ErrUncertain)
		}
		persistErr := m.save(e)
		if persistErr == nil && (e.record.BackendQuiesced || e.record.BackendSettled) && e.backendDone != nil {
			close(e.backendDone)
			e.backendDone = nil
		}
		close(e.cleaning)
		e.cleaning = nil
		e.cleanupCancel = nil
		uncertain := e.record.Uncertain
		if persistErr == nil && (e.record.Settled || e.record.completedCapture()) {
			m.forgetSettled(e)
		}
		settled := e.record.Settled && persistErr == nil
		record = e.record
		e.mu.Unlock()
		if settled {
			m.releaseMetadata(record)
		}
		if uncertain {
			cleanupErr = errors.Join(cleanupErr, ErrUncertain)
		}
		return errors.Join(cleanupErr, persistErr)
	}
}

// Drop settled entries from memory. Retain older caller-supplied IDs on disk.
func (m *Manager) forgetSettled(e *entry) {
	name, err := key(e.record.Kind, e.record.ID)
	if err != nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.entries[name] == e {
		delete(m.entries, name)
		m.identities[name] = e.record.RuntimeAssignedID
	}
	if resources := m.resources[e.record.ResourceID]; resources != nil {
		delete(resources, name)
		if len(resources) == 0 {
			delete(m.resources, e.record.ResourceID)
		}
	}
}

func (m *Manager) cleanup(ctx context.Context, e *entry, record Record, fn func(context.Context, Record) error) error {
	completed := false
	defer func() {
		if completed {
			return
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		e.record.Uncertain = true
		e.record.Active = false
		_ = m.save(e)
		close(e.cleaning)
		e.cleaning = nil
		e.cleanupCancel = nil
	}()
	err := fn(context.WithValue(ctx, workKey{}, &work{manager: m, entry: e, cleanup: true}), record)
	completed = true
	return err
}

// Join keeps an admitted lower-layer request attached to this owner after its
// caller stops waiting. A failed lower-layer call retains uncertainty because
// the remote worker may outlive the RPC connection.
func Join(ctx context.Context, fn func(context.Context) error) error {
	w, _ := ctx.Value(workKey{}).(*work)
	if w == nil {
		return fn(ctx)
	}
	w.entry.mu.Lock()
	if !w.cleanup && (w.entry.record.Canceled || ctx.Err() != nil) {
		w.entry.mu.Unlock()
		return ErrCanceled
	}
	w.entry.record.ChildWork++
	w.entry.record.MayHaveEffects = true
	w.entry.record.Uncertain = true
	err := w.manager.save(w.entry)
	w.entry.mu.Unlock()
	if err != nil {
		return err
	}
	child := *w
	child.joined++
	if err = fn(context.WithValue(ctx, workKey{}, &child)); err != nil {
		return err
	}
	w.entry.mu.Lock()
	w.entry.record.ChildWork--
	w.entry.record.Uncertain = w.entry.record.ChildWork > 0
	err = w.manager.save(w.entry)
	w.entry.mu.Unlock()
	return err
}

func ID(ctx context.Context) string {
	w, _ := ctx.Value(workKey{}).(*work)
	if w == nil {
		return ""
	}
	return w.entry.record.ID
}

func SetResource(ctx context.Context, id string, backend ...string) error {
	return bindResource(ctx, id, false, nil, backend...)
}

// BindRestoreSandbox records CRI ownership before the first local metadata write.
// Until StartRestoreBackend commits, cleanup only needs to roll back CRI resources.
func BindRestoreSandbox(ctx context.Context, id, backend string) error {
	return bindResource(ctx, id, true, nil, backend)
}

// BindCheckpoint rechecks the source sandbox under the retirement admission lock.
// Its on-disk fence can be discarded safely once the sandbox is removed.
func BindCheckpoint(ctx context.Context, id, backend string, exists func() error) error {
	return bindResource(ctx, id, false, exists, backend)
}

func bindResource(ctx context.Context, id string, beforeBackend bool, exists func() error, backend ...string) error {
	if id == "" {
		return errors.New("pod operation resource identity must not be empty")
	}
	w, _ := ctx.Value(workKey{}).(*work)
	if w == nil {
		return nil
	}
	w.manager.admission.Lock()
	defer w.manager.admission.Unlock()
	if exists != nil {
		if err := exists(); err != nil {
			return err
		}
	}
	if !w.cleanup {
		if err := w.manager.resourceRetired(id); err != nil {
			return err
		}
	}
	w.entry.mu.Lock()
	defer w.entry.mu.Unlock()
	if w.entry.record.ResourceID != "" && w.entry.record.ResourceID != id {
		return ErrMismatch
	}
	if w.entry.record.ResourceID == "" {
		w.entry.record.BackendNotStarted = beforeBackend
	}
	w.entry.record.ResourceID = id
	if len(backend) > 0 {
		if w.entry.record.Backend != "" && w.entry.record.Backend != backend[0] {
			return ErrMismatch
		}
		w.entry.record.Backend = backend[0]
	}
	w.entry.record.MayHaveEffects = true
	if err := w.manager.save(w.entry); err != nil {
		return err
	}
	name, _ := key(w.entry.record.Kind, w.entry.record.ID)
	w.manager.mu.Lock()
	w.manager.indexResource(w.entry.record, name)
	w.manager.mu.Unlock()
	return nil
}

// StartRestoreBackend writes dispatch intent before native restore work can reach the backend.
// Older records lack BackendNotStarted and still require native settlement.
func StartRestoreBackend(ctx context.Context) error {
	w, _ := ctx.Value(workKey{}).(*work)
	if w == nil {
		return nil
	}
	w.entry.mu.Lock()
	defer w.entry.mu.Unlock()
	if w.entry.record.Canceled || ctx.Err() != nil {
		return ErrCanceled
	}
	previous := w.entry.record.BackendNotStarted
	w.entry.record.BackendNotStarted = false
	if err := w.manager.save(w.entry); err != nil {
		w.entry.record.BackendNotStarted = previous
		return err
	}
	return nil
}

func SetCheckpointOutput(ctx context.Context, output CheckpointOutput) error {
	w, _ := ctx.Value(workKey{}).(*work)
	if w == nil {
		return errors.New("checkpoint output requires operation ownership")
	}
	w.entry.mu.Lock()
	defer w.entry.mu.Unlock()
	if w.entry.record.Canceled || ctx.Err() != nil {
		return ErrCanceled
	}
	w.entry.record.Output = &output
	return w.manager.save(w.entry)
}

func CheckJoined(ctx context.Context) error {
	w, _ := ctx.Value(workKey{}).(*work)
	if w == nil {
		return nil
	}
	w.entry.mu.Lock()
	defer w.entry.mu.Unlock()
	if w.entry.record.ChildWork != w.joined || (w.entry.record.Uncertain && w.joined == 0) {
		return ErrUncertain
	}
	return nil
}

func Directory(root, scope string) string {
	sum := sha256.Sum256([]byte(scope))
	return filepath.Join(root, hex.EncodeToString(sum[:]))
}

func CanRecover(ctx context.Context, dir, bootID string, kind int32, id string) error {
	if id == "" {
		return nil
	}
	if w, _ := ctx.Value(workKey{}).(*work); w != nil && w.manager.dir == dir && w.entry.record.ID == id && w.entry.record.Kind == kind {
		w.entry.mu.Lock()
		defer w.entry.mu.Unlock()
		if !w.cleanup && (w.entry.record.ChildWork != w.joined || (w.entry.record.Uncertain && w.joined == 0)) {
			return ErrUncertain
		}
		return nil
	}
	r, err := Read(dir, kind, id)
	if err != nil {
		return err
	}
	if !recoverable(r, bootID) {
		return ErrUncertain
	}
	return nil
}

// WithCleanup carries ownership into cleanup that must finish after cancellation.
func WithCleanup(ctx, owner context.Context) context.Context {
	if w, ok := owner.Value(workKey{}).(*work); ok {
		return context.WithValue(ctx, workKey{}, &work{manager: w.manager, entry: w.entry, cleanup: true, joined: w.joined})
	}
	return ctx
}

// Attach admits work on resources returned by a completed operation. Restore
// starts use the same fence as preparation, so removal cannot overtake a start
// that already obtained its container before cancellation.
func (m *Manager) Attach(ctx context.Context, kind int32, id string, fn func(context.Context) error) (retErr error) {
	e, err := m.load(kind, id)
	if err != nil {
		return err
	}
	e.mu.Lock()
	if e.record.Canceled {
		e.mu.Unlock()
		return ErrCanceled
	}
	if err := ctx.Err(); err != nil {
		e.mu.Unlock()
		return err
	}
	if !e.record.Succeeded || e.record.Uncertain || (e.record.Active && e.attached == 0) {
		// Attached children intentionally retain uncertainty until all have joined.
		if e.attached == 0 {
			e.mu.Unlock()
			return ErrUncertain
		}
	}
	if e.record.Fingerprint == "" || !e.record.Succeeded {
		e.mu.Unlock()
		return ErrUncertain
	}
	if e.attached == 0 {
		e.done = make(chan struct{})
	}
	e.attached++
	e.record.Active = true
	e.record.OwnerPID = os.Getpid()
	e.record.OwnerStart = m.ownerStart
	e.record.BootID = m.bootID
	e.record.ChildWork++
	e.record.Uncertain = true
	e.record.MayHaveEffects = true
	err = m.save(e)
	if err != nil {
		e.attached--
		if e.attached == 0 {
			close(e.done)
			e.done = nil
			e.record.Active = false
		}
		e.mu.Unlock()
		return errors.Join(err, ErrUncertain)
	}
	childCtx, cancel := context.WithCancel(ctx)
	if e.attachedCancels == nil {
		e.attachedCancels = make(map[uint64]context.CancelFunc)
	}
	e.nextAttach++
	attachedID := e.nextAttach
	e.attachedCancels[attachedID] = cancel
	e.mu.Unlock()
	completed := false
	defer func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		delete(e.attachedCancels, attachedID)
		cancel()
		var rejected beforeEffectsError
		if completed && (retErr == nil || errors.As(retErr, &rejected)) {
			e.record.ChildWork--
		}
		e.record.Uncertain = e.record.ChildWork > 0 || !completed
		e.attached--
		if e.record.ChildWork > e.attached {
			retErr = errors.Join(retErr, ErrUncertain)
		}
		if e.attached == 0 {
			e.record.Active = false
		}
		persistErr := m.save(e)
		if persistErr != nil {
			e.record.Uncertain = true
			retErr = errors.Join(retErr, ErrUncertain)
		}
		if e.attached == 0 {
			close(e.done)
			e.done = nil
		}
		retErr = errors.Join(retErr, persistErr)
	}()
	retErr = fn(context.WithValue(childCtx, workKey{}, &work{manager: m, entry: e, joined: 1}))
	if retErr == nil && childCtx.Err() != nil {
		retErr = childCtx.Err()
	}
	completed = true
	return retErr
}

// RecoveryRecords returns operations whose persisted state needs settlement.
// Prepared successful restores remain available for ordinary container starts.
func (m *Manager) RecoveryRecords() []Record { return append([]Record(nil), m.recovery...) }

func (m *Manager) releaseMetadata(record Record) {
	if record.Metadata == "" {
		return
	}
	name, _ := key(record.Kind, record.ID)
	m.admission.Lock()
	defer m.admission.Unlock()
	if m.targets[record.Metadata] == name {
		delete(m.targets, record.Metadata)
	}
}

// RecoveryError reports records that need repair before new Pod operations can run.
func (m *Manager) RecoveryError() error { return m.recoveryErr }

// FenceExistingSources restricts an unidentified checkpoint to the sandboxes
// already present in the durable store. Call it before publishing the manager.
func (m *Manager) FenceExistingSources(list func() ([]string, error)) error {
	if m.unknownCheckpoint == nil {
		return nil
	}
	ids, err := list()
	if err != nil {
		return err
	}
	for _, id := range ids {
		m.blockedResources[id] = m.unknownCheckpoint
	}
	m.unknownCheckpoint = nil
	return nil
}

// ResourceError preserves a damaged operation's fence during ordinary CRI calls.
func (m *Manager) ResourceError(id, restoreID string) error {
	if err := m.blockedResources[id]; err != nil {
		return err
	}
	if restoreID != "" {
		name, err := key(Restore, restoreID)
		if err != nil {
			return err
		}
		if err := m.unreadable[name]; err != nil {
			return err
		}
	}
	return m.unknownCheckpoint
}

// StateDirectory is the directory holding this namespace's durable records.
func (m *Manager) StateDirectory() string { return m.dir }

// SetReservation records the preallocated sandbox name owner before validation
// or backend dispatch. A reservation alone does not declare runtime effects.
func SetReservation(ctx context.Context, id string) error {
	w, _ := ctx.Value(workKey{}).(*work)
	if w == nil || id == "" {
		return errors.New("restore admission and reservation identity are required")
	}
	w.entry.mu.Lock()
	defer w.entry.mu.Unlock()
	if w.entry.record.Canceled || ctx.Err() != nil {
		return ErrCanceled
	}
	if w.entry.record.ReservationID != "" && w.entry.record.ReservationID != id {
		return ErrMismatch
	}
	w.entry.record.ReservationID = id
	return w.manager.save(w.entry)
}
