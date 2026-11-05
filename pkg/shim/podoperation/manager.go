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

package podoperation

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/containerd/errdefs"
)

type record struct {
	Operation
	Binding        string            `json:"binding,omitempty"`
	Fenced         bool              `json:"fenced"`
	Settled        bool              `json:"settled"`
	Quiesced       bool              `json:"quiesced,omitempty"`
	Uncertain      bool              `json:"uncertain"`
	Steps          map[string]string `json:"steps"`
	Targets        map[string]bool   `json:"targets"`
	RetiredTargets map[string]bool   `json:"retiredTargets,omitempty"`
}

type entry struct {
	record
	active map[string]chan struct{}
}

// Manager fences dispatch independently of task locks and native worker lifetime.
type Manager struct {
	mu        sync.Mutex
	directory string
	entries   map[Operation]*entry
}

// NewManager reloads interrupted dispatch as uncertain until runtime recovery.
func NewManager(directory string) (*Manager, error) {
	if !filepath.IsAbs(directory) {
		return nil, errors.New("shim Pod operation directory must be absolute")
	}
	if err := makeDurableDirectory(directory); err != nil {
		return nil, err
	}
	m := &Manager{directory: directory, entries: map[Operation]*entry{}}
	files, err := os.ReadDir(directory)
	if err != nil {
		return nil, err
	}
	for _, file := range files {
		if !strings.HasSuffix(file.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(directory, file.Name()))
		if err != nil {
			return nil, err
		}
		e := &entry{active: map[string]chan struct{}{}}
		if err := json.Unmarshal(data, &e.record); err != nil {
			return nil, err
		}
		if err := e.Operation.Validate(); err != nil {
			return nil, err
		}
		if file.Name() != m.filename(e.Operation) {
			return nil, errors.New("shim Pod operation identity does not match its journal filename")
		}
		if e.Steps == nil || e.Targets == nil {
			return nil, errors.New("shim Pod operation journal is missing steps or targets")
		}
		if e.Settled && (!e.Fenced || e.Uncertain) {
			return nil, errors.New("shim Pod operation journal has inconsistent settlement state")
		}
		if e.Quiesced && (!e.Fenced || e.Settled || e.Uncertain) {
			return nil, errors.New("shim Pod operation journal has inconsistent quiescence state")
		}
		for target, present := range e.Targets {
			if target == "" || !present {
				return nil, errors.New("shim Pod operation journal has an invalid target")
			}
		}
		for target, retired := range e.RetiredTargets {
			if e.Kind != Restore || !retired || !e.Targets[target] {
				return nil, errors.New("shim Pod operation journal has an invalid retired target")
			}
		}
		for key, state := range e.Steps {
			step, target, ok := strings.Cut(key, "\x00")
			if !ok || !validStep(e.Kind, step) || !e.Targets[target] || (state != "active" && state != "done" && state != "recovered") || ((e.Settled || e.Quiesced) && state == "active") {
				return nil, errors.New("shim Pod operation journal has an invalid step")
			}
		}
		for _, state := range e.Steps {
			if state == "active" {
				e.Uncertain = true
			}
		}
		m.entries[e.Operation] = e
	}
	return m, nil
}

func makeDurableDirectory(directory string) error {
	directory = filepath.Clean(directory)
	if err := os.MkdirAll(directory, 0700); err != nil {
		return err
	}
	// A durable record cannot fence dispatch if a crash loses its parent links.
	// Existing links may remain unsynced after an earlier initialization failed.
	for current := directory; ; current = filepath.Dir(current) {
		dir, err := os.Open(current)
		if err != nil {
			return err
		}
		if err := errors.Join(dir.Sync(), dir.Close()); err != nil {
			return err
		}
		if current == filepath.Dir(current) {
			return nil
		}
	}
}

func (m *Manager) filename(operation Operation) string {
	return fmt.Sprintf("%x.json", sha256.Sum256([]byte(operation.Kind+"\x00"+operation.ID)))
}

func (m *Manager) persist(e *entry) error {
	data, err := json.Marshal(e.record)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(m.directory, ".operation-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return err
	}
	if err := os.Rename(f.Name(), filepath.Join(m.directory, m.filename(e.Operation))); err != nil {
		return err
	}
	dir, err := os.Open(m.directory)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func (m *Manager) get(operation Operation) *entry {
	e := m.entries[operation]
	if e == nil {
		e = &entry{record: record{Operation: operation, Steps: map[string]string{}, Targets: map[string]bool{}}, active: map[string]chan struct{}{}}
		m.entries[operation] = e
	}
	return e
}

// Bind persists the controller's sandbox association before it admits work or
// cancellation. A wrong-target cancellation cannot fence an existing operation.
func (m *Manager) Bind(operation Operation, binding string) error {
	if err := operation.Validate(); err != nil {
		return err
	}
	if binding == "" {
		return errdefs.ErrInvalidArgument
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.get(operation)
	if e.Binding != "" && e.Binding != binding {
		return fmt.Errorf("pod operation belongs to sandbox %q: %w", e.Binding, errdefs.ErrFailedPrecondition)
	}
	e.Binding = binding
	return m.persist(e)
}

// Owner returns the operation that owns a restored container, including a
// canceled operation whose delayed Create or Start must remain rejected.
func (m *Manager) Owner(target string) (Operation, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for operation, e := range m.entries {
		if operation.Kind == Restore && e.Targets[target] {
			return operation, true
		}
	}
	return Operation{}, false
}

func validStep(kind, step string) bool {
	switch step {
	case "create", "start", "restore":
		return kind == Restore
	case "checkpoint", "pause", "resume":
		return kind == Checkpoint
	default:
		return false
	}
}

// Begin persists admission before dispatch. Native work owns its lifetime after
// that point; request cancellation must not kill only the runc parent and leave
// CRIU running beyond an apparent completion.
func (m *Manager) Begin(ctx context.Context, operation Operation, target, step string) (context.Context, func(error) error, error) {
	if err := operation.Validate(); err != nil {
		return nil, nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if target == "" || !validStep(operation.Kind, step) {
		return nil, nil, errdefs.ErrInvalidArgument
	}
	key := step + "\x00" + target
	m.mu.Lock()
	defer m.mu.Unlock()
	if operation.Kind == Restore {
		for previous, entry := range m.entries {
			if previous.Kind == Restore && previous != operation && entry.Targets[target] {
				return nil, nil, fmt.Errorf("container belongs to another Pod restore operation: %w", errdefs.ErrFailedPrecondition)
			}
		}
	}
	e := m.get(operation)
	if e.Fenced {
		return nil, nil, fmt.Errorf("pod operation is canceled: %w", errdefs.ErrFailedPrecondition)
	}
	if e.RetiredTargets[target] {
		return nil, nil, fmt.Errorf("container is retired: %w", errdefs.ErrFailedPrecondition)
	}
	if e.Uncertain {
		return nil, nil, fmt.Errorf("pod operation backend completion is unconfirmed: %w", errdefs.ErrFailedPrecondition)
	}
	if _, ok := e.Steps[key]; ok {
		return nil, nil, errdefs.ErrAlreadyExists
	}
	e.Steps[key], e.Targets[target] = "active", true
	if err := m.persist(e); err != nil {
		e.Uncertain = true
		return nil, nil, err
	}
	done := make(chan struct{})
	e.active[key] = done
	finish := func(result error) error {
		m.mu.Lock()
		defer m.mu.Unlock()
		e.Steps[key] = "done"
		if result != nil {
			e.Uncertain = true
		}
		err := m.persist(e)
		if err != nil {
			e.Uncertain = true
		}
		delete(e.active, key)
		close(done)
		return err
	}
	return context.WithoutCancel(ctx), finish, nil
}

// RetireTargetAndWait fences a container before Delete removes inputs that a
// delayed Create may still use. Other containers in the Pod remain admitted.
func (m *Manager) RetireTargetAndWait(ctx context.Context, operation Operation, target string) error {
	if err := operation.Validate(); err != nil {
		return err
	}
	if operation.Kind != Restore || target == "" {
		return errdefs.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	for previous, entry := range m.entries {
		if previous.Kind == Restore && previous != operation && entry.Targets[target] {
			m.mu.Unlock()
			return fmt.Errorf("container belongs to another Pod restore operation: %w", errdefs.ErrFailedPrecondition)
		}
	}
	e := m.get(operation)
	if e.RetiredTargets == nil {
		e.RetiredTargets = map[string]bool{}
	}
	e.Targets[target], e.RetiredTargets[target] = true, true
	if err := m.persist(e); err != nil {
		m.mu.Unlock()
		return err
	}
	var waits []chan struct{}
	for key, done := range e.active {
		_, activeTarget, _ := strings.Cut(key, "\x00")
		if activeTarget == target {
			waits = append(waits, done)
		}
	}
	m.mu.Unlock()
	for _, done := range waits {
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if e.Uncertain {
		return fmt.Errorf("pod operation backend completion is unconfirmed: %w", errdefs.ErrFailedPrecondition)
	}
	// Persist the joined state too: an earlier successful fence does not prove
	// that an admitted worker's completion reached disk.
	return m.persist(e)
}

// PausedTargets excludes pauses already released by normal source recovery.
// A later independent pause must not be undone by the first late cancellation.
func (m *Manager) PausedTargets(operation Operation) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.entries[operation]
	if e == nil || e.Settled {
		return nil
	}
	var targets []string
	for target := range e.Targets {
		if e.Steps["pause\x00"+target] == "done" && e.Steps["resume\x00"+target] != "done" {
			targets = append(targets, target)
		}
	}
	return targets
}

// BeginPauseRelease records ordinary Resume/Delete as well as operation cleanup
// before they release a source pause. The caller serializes task pause changes.
func (m *Manager) BeginPauseRelease(target string) (func(error) error, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := "resume\x00" + target
	var owned []*entry
	for operation, e := range m.entries {
		if operation.Kind != Checkpoint || e.Settled || !e.Targets[target] || e.Steps["pause\x00"+target] == "" || e.Steps[key] == "done" || e.active[key] != nil {
			continue
		}
		if e.Uncertain {
			return nil, errdefs.ErrFailedPrecondition
		}
		owned = append(owned, e)
	}
	for i, e := range owned {
		e.Steps[key] = "active"
		if err := m.persist(e); err != nil {
			for _, previous := range owned[:i+1] {
				delete(previous.Steps, key)
				previous.Uncertain = true
				_ = m.persist(previous)
			}
			return nil, err
		}
	}
	for _, e := range owned {
		e.active[key] = make(chan struct{})
	}
	return func(result error) error {
		m.mu.Lock()
		defer m.mu.Unlock()
		var failures []error
		for _, e := range owned {
			e.Steps[key] = "done"
			if result != nil {
				e.Uncertain = true
			}
			if err := m.persist(e); err != nil {
				e.Uncertain = true
				failures = append(failures, err)
			}
			close(e.active[key])
			delete(e.active, key)
		}
		return errors.Join(failures...)
	}, nil
}

// Fence rejects future dispatch without waiting for admitted work. Controllers
// use it before sending a lower abort needed to unblock that admitted work.
func (m *Manager) Fence(operation Operation) ([]string, bool, error) {
	if err := operation.Validate(); err != nil {
		return nil, false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.get(operation)
	e.Fenced = true
	if err := m.persist(e); err != nil {
		e.Uncertain = true
		return nil, false, err
	}
	if e.Settled {
		return nil, true, nil
	}
	targets := make([]string, 0, len(e.Targets))
	for target := range e.Targets {
		targets = append(targets, target)
	}
	return targets, false, nil
}

// FenceAndWait acknowledges only native work that finished in this shim.
// Interrupted work loaded from disk remains uncertain until runtime recovery
// supplies authoritative evidence; neither transport loss nor restart is proof.
func (m *Manager) FenceAndWait(ctx context.Context, operation Operation) ([]string, error) {
	targets, uncertain, err := m.FenceAndWaitForRecovery(ctx, operation)
	if err != nil {
		return nil, err
	}
	if uncertain {
		return nil, fmt.Errorf("pod operation backend completion is unconfirmed: %w", errdefs.ErrFailedPrecondition)
	}
	return targets, nil
}

// FenceAndWaitForRecovery exposes unresolved dispatch to a controller that can
// ask its authoritative lower backend to recover it. Uncertainty is not success;
// only that lower completion barrier can authorize SettleAfterRecovery.
func (m *Manager) FenceAndWaitForRecovery(ctx context.Context, operation Operation) ([]string, bool, error) {
	if err := operation.Validate(); err != nil {
		return nil, false, err
	}
	m.mu.Lock()
	e := m.get(operation)
	e.Fenced = true
	if err := m.persist(e); err != nil {
		e.Uncertain = true
		m.mu.Unlock()
		return nil, true, err
	}
	waits := make([]chan struct{}, 0, len(e.active))
	for _, done := range e.active {
		waits = append(waits, done)
	}
	m.mu.Unlock()
	for _, done := range waits {
		select {
		case <-done:
		case <-ctx.Done():
			return nil, true, ctx.Err()
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if e.Settled {
		return nil, false, nil
	}
	targets := make([]string, 0, len(e.Targets))
	for target := range e.Targets {
		targets = append(targets, target)
	}
	return targets, e.Uncertain, nil
}

// Status distinguishes admitted live work from unresolved work after restart.
func (m *Manager) Status(operation Operation) (fenced, active, uncertain bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e := m.entries[operation]; e != nil {
		return e.Fenced, len(e.active) > 0, e.Uncertain
	}
	return false, false, false
}

// Settle records completed recovery so a duplicate cancel cannot undo a later
// operation's pause or remove resources after their ownership transferred.
func (m *Manager) Settle(operation Operation) error {
	return m.settle(operation, false, false)
}

// SettleAfterRecovery requires the caller to have obtained a successful lower
// completion barrier. It resolves transport/restart uncertainty in a controller;
// a runtime without such authoritative evidence must use strict Settle instead.
func (m *Manager) SettleAfterRecovery(operation Operation) error {
	return m.settle(operation, true, false)
}

// Quiesce retains targets for a later destructive cancel after native work ends.
func (m *Manager) Quiesce(operation Operation) error {
	return m.settle(operation, false, true)
}

// QuiesceAfterRecovery requires a successful lower native completion barrier.
func (m *Manager) QuiesceAfterRecovery(operation Operation) error {
	return m.settle(operation, true, true)
}

func (m *Manager) IsQuiesced(operation Operation) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.entries[operation]
	return e != nil && (e.Quiesced || e.Settled) && e.Fenced && !e.Uncertain && len(e.active) == 0
}

func (m *Manager) settle(operation Operation, recovered, quiesce bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.entries[operation]
	if e == nil || !e.Fenced || len(e.active) != 0 || (e.Uncertain && !recovered) {
		return errdefs.ErrFailedPrecondition
	}
	e.Uncertain = false
	if !e.Settled {
		e.Quiesced = quiesce
		e.Settled = !quiesce
	}
	if recovered {
		for step, state := range e.Steps {
			if state == "active" {
				e.Steps[step] = "recovered"
			}
		}
	}
	if err := m.persist(e); err != nil {
		e.Settled = false
		e.Quiesced = false
		e.Uncertain = true
		return err
	}
	return nil
}
