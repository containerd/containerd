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

type Record struct {
	Version        int    `json:"version"`
	ID             string `json:"id"`
	Kind           int32  `json:"kind"`
	Fingerprint    string `json:"fingerprint,omitempty"`
	Metadata       string `json:"metadata,omitempty"`
	ReservationID  string `json:"reservationID,omitempty"`
	BootID         string `json:"bootID"`
	Canceled       bool   `json:"canceled,omitempty"`
	Active         bool   `json:"active,omitempty"`
	Uncertain      bool   `json:"uncertain,omitempty"`
	ChildWork      int    `json:"childWork,omitempty"`
	Settled        bool   `json:"settled,omitempty"`
	Response       []byte `json:"response,omitempty"`
	Succeeded      bool   `json:"succeeded,omitempty"`
	ResourceID     string `json:"resourceID,omitempty"`
	OwnerPID       int    `json:"ownerPID,omitempty"`
	OwnerStart     string `json:"ownerStart,omitempty"`
	MayHaveEffects bool   `json:"mayHaveEffects,omitempty"`
	Backend        string `json:"backend,omitempty"`
}

type entry struct {
	mu              sync.Mutex
	record          Record
	cancel          context.CancelFunc
	done            chan struct{}
	cleaning        chan struct{}
	attached        int
	attachedCancels map[uint64]context.CancelFunc
	nextAttach      uint64
}

const maxJournalRecords = 1024
const maxJournalRecordSize = 1 << 20

// The replay fence is retained even after success. Bound its population rather
// than deleting old identities and allowing delayed requests to execute again.
type Manager struct {
	identities map[string]struct{}
	dir        string
	bootID     string
	ownerStart string
	mu         sync.Mutex
	entries    map[string]*entry
	admission  sync.Mutex
	targets    map[string]string
	recovery   []Record
}

type work struct {
	manager *Manager
	entry   *entry
	cleanup bool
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
	m := &Manager{dir: dir, bootID: bootID, ownerStart: start, entries: make(map[string]*entry), targets: make(map[string]string)}
	m.identities = make(map[string]struct{})
	files, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, file := range files {
		if file.IsDir() || !strings.HasSuffix(file.Name(), ".json") {
			continue
		}
		f, err := os.Open(filepath.Join(dir, file.Name()))
		if err != nil {
			return nil, err
		}
		data, err := io.ReadAll(io.LimitReader(f, maxJournalRecordSize+1))
		closeErr := f.Close()
		if closeErr != nil {
			return nil, closeErr
		}
		if len(data) > maxJournalRecordSize {
			return nil, errors.New("pod operation record exceeds size limit")
		}
		if err != nil {
			return nil, err
		}
		var identity Record
		if err := json.Unmarshal(data, &identity); err != nil {
			return nil, err
		}
		name, err := key(identity.Kind, identity.ID)
		if err != nil || name != file.Name() {
			return nil, errors.New("invalid Pod operation record filename")
		}
		m.identities[name] = struct{}{}
		record, err := Read(dir, identity.Kind, identity.ID)
		if err != nil {
			return nil, err
		}
		if !record.Settled && record.Fingerprint != "" && (record.Canceled || record.Active || record.Uncertain || !record.Succeeded) {
			m.recovery = append(m.recovery, record)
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

func ensureDirectory(dir string) error {
	info, err := os.Stat(dir)
	if err == nil {
		if !info.IsDir() {
			return errors.New("pod operation state path is not a directory")
		}
		return nil
	}
	if !os.IsNotExist(err) {
		return err
	}
	parent := filepath.Dir(dir)
	if parent == dir {
		return err
	}
	if err := ensureDirectory(parent); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0700); err != nil && !os.IsExist(err) {
		return err
	}
	f, err := os.Open(parent)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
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

func (m *Manager) load(kind int32, id string) (*entry, error) {
	name, err := key(kind, id)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	e := m.entries[name]
	if e == nil {
		if _, known := m.identities[name]; !known {
			if len(m.identities) >= maxJournalRecords {
				m.mu.Unlock()
				return nil, errors.New("pod operation journal capacity reached; existing replay fences must be retained")
			}
			m.identities[name] = struct{}{}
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
	return e, nil
}

func Read(dir string, kind int32, id string) (Record, error) {
	name, err := key(kind, id)
	if err != nil {
		return Record{}, err
	}
	f, err := os.Open(filepath.Join(dir, name))
	if err != nil {
		return Record{}, err
	}
	defer f.Close()
	var r Record
	decoder := json.NewDecoder(io.LimitReader(f, maxJournalRecordSize))
	if err := decoder.Decode(&r); err != nil {
		return r, err
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return r, errors.New("trailing data in Pod operation record")
	}
	if r.Fingerprint == "" && !r.Canceled && (r.Active || r.Succeeded || r.Uncertain || r.MayHaveEffects || r.ResourceID != "" || r.Backend != "" || r.Metadata != "" || r.ReservationID != "") {
		return r, errors.New("pod operation effects have no admission record")
	}
	if r.Version != 1 || r.ID != id || r.Kind != kind || r.BootID == "" || r.ChildWork < 0 || (r.ChildWork > 0 && !r.Uncertain) || (r.Active && (r.OwnerPID <= 0 || r.OwnerStart == "")) || (r.Settled && (!r.Canceled || r.Active || r.Uncertain)) {
		return r, errors.New("invalid Pod operation record")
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
	if fingerprint == "" {
		return nil, fmt.Errorf("pod operation request fingerprint is required: %w", errdefs.ErrInvalidArgument)
	}
	m.admission.Lock()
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
		e.mu.Unlock()
		m.admission.Unlock()
		return nil, ErrDuplicate
	}
	if err := ctx.Err(); err != nil {
		e.mu.Unlock()
		m.admission.Unlock()
		return nil, err
	}
	name, err := key(kind, id)
	if err != nil {
		e.mu.Unlock()
		m.admission.Unlock()
		return nil, err
	}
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
	e.mu.Unlock()
	return response, errors.Join(runErr, persistErr)
}

// Cancel writes its fence before waiting. Cleanup owns the operation after its
// original worker has returned; a second caller waits for that cleanup owner.
func (m *Manager) Cancel(ctx context.Context, kind int32, id string, cleanup func(context.Context, Record) error) error {
	e, err := m.load(kind, id)
	if err != nil {
		return err
	}
	for {
		e.mu.Lock()
		e.record.Canceled = true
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
		if e.cancel != nil {
			e.cancel()
		}
		for _, cancel := range e.attachedCancels {
			cancel()
		}
		wait := e.done
		if wait == nil {
			wait = e.cleaning
		}
		if wait != nil {
			e.mu.Unlock()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-wait:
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
		record := e.record
		e.mu.Unlock()
		cleanupErr := m.cleanup(ctx, e, record, cleanup)
		e.mu.Lock()
		e.record.Active = false
		if cleanupErr == nil && ctx.Err() == nil && e.record.ChildWork == priorChildren {
			e.record.ChildWork = 0
			e.record.Uncertain = false
			e.record.Settled = true
		} else if cleanupErr == nil {
			cleanupErr = errors.Join(ctx.Err(), ErrUncertain)
		}
		persistErr := m.save(e)
		close(e.cleaning)
		e.cleaning = nil
		uncertain := e.record.Uncertain
		if persistErr == nil && e.record.Settled {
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

// Settled fences remain on disk; their cache entries do not retain memory for
// every Pod UID ever admitted by a long-lived daemon.
func (m *Manager) forgetSettled(e *entry) {
	name, err := key(e.record.Kind, e.record.ID)
	if err != nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.entries[name] == e {
		delete(m.entries, name)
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
	if err = fn(ctx); err != nil {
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
	if id == "" {
		return errors.New("pod operation resource identity must not be empty")
	}
	w, _ := ctx.Value(workKey{}).(*work)
	if w == nil {
		return nil
	}
	w.entry.mu.Lock()
	defer w.entry.mu.Unlock()
	if w.entry.record.ResourceID != "" && w.entry.record.ResourceID != id {
		return ErrMismatch
	}
	w.entry.record.ResourceID = id
	if len(backend) > 0 {
		if w.entry.record.Backend != "" && w.entry.record.Backend != backend[0] {
			return ErrMismatch
		}
		w.entry.record.Backend = backend[0]
	}
	w.entry.record.MayHaveEffects = true
	return w.manager.save(w.entry)
}

func CheckJoined(ctx context.Context) error {
	w, _ := ctx.Value(workKey{}).(*work)
	if w == nil {
		return nil
	}
	w.entry.mu.Lock()
	defer w.entry.mu.Unlock()
	if w.entry.record.Uncertain {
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
		if w.entry.record.Uncertain && !w.cleanup {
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
		return context.WithValue(ctx, workKey{}, &work{manager: w.manager, entry: w.entry, cleanup: true})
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
	retErr = fn(context.WithValue(childCtx, workKey{}, &work{manager: m, entry: e}))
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
