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
)

func (m *Manager) indexResource(record Record, name string) {
	if m.resources[record.ResourceID] == nil {
		m.resources[record.ResourceID] = make(map[string]Record)
	}
	m.resources[record.ResourceID][name] = record
}

func (m *Manager) HasResource(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.resources[id]) > 0
}

func (m *Manager) retirementPath(id string) string {
	return filepath.Join(m.dir, "retired-sandboxes", fmt.Sprintf("%x.json", sha256.Sum256([]byte(id))))
}

func (m *Manager) resourceRetired(id string) error {
	if m.retired[id] {
		return ErrCanceled
	}
	data, err := os.ReadFile(m.retirementPath(id))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var resource string
	if err := json.Unmarshal(data, &resource); err != nil {
		return err
	}
	if resource != id {
		return ErrMismatch
	}
	return ErrCanceled
}

func (m *Manager) fenceResource(id string) error {
	if id == "" {
		return errors.New("retired sandbox identity must not be empty")
	}
	if m.retired[id] {
		return nil
	}
	if err := m.resourceRetired(id); errors.Is(err, ErrCanceled) {
		file, err := os.Open(m.retirementPath(id))
		if err != nil {
			return err
		}
		if err := errors.Join(file.Sync(), file.Close()); err != nil {
			return err
		}
		if err := ensureDirectory(filepath.Dir(m.retirementPath(id))); err != nil {
			return err
		}
		m.retired[id] = true
		return nil
	} else if err != nil {
		return err
	}
	path := m.retirementPath(id)
	directory := filepath.Dir(path)
	if err := ensureDirectory(directory); err != nil {
		return err
	}
	file, err := os.CreateTemp(directory, ".retirement-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if err = json.NewEncoder(file).Encode(id); err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return err
	}
	dir, err := os.Open(directory)
	if err != nil {
		return err
	}
	if err := errors.Join(dir.Sync(), dir.Close()); err != nil {
		return err
	}
	m.retired[id] = true
	return nil
}

// ForgetRemovedResource drops the retirement fence after both sandbox stores
// have deleted the ID. New admission checks the store under the same lock.
func (m *Manager) ForgetRemovedResource(id string) error {
	m.admission.Lock()
	defer m.admission.Unlock()
	err := os.Remove(m.retirementPath(id))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// PruneRetirements finishes interrupted removals and reclaims fences left by
// older daemons. A resurrected unlink is harmless and retried on startup.
func (m *Manager) PruneRetirements(exists func(string) (bool, error)) error {
	m.admission.Lock()
	defer m.admission.Unlock()
	dir := filepath.Join(m.dir, "retired-sandboxes")
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var id string
		if err := json.Unmarshal(data, &id); err != nil {
			return err
		}
		if id == "" || m.retirementPath(id) != path {
			return ErrMismatch
		}
		present, err := exists(id)
		if err != nil {
			return err
		}
		if !present {
			if err := os.Remove(path); err != nil {
				return err
			}
		}
	}
	return nil
}

// RetireResource excludes new bindings before joining every operation already
// bound to the sandbox. Its callback must preserve ordinary CRI stop metadata.
func (m *Manager) RetireResource(ctx context.Context, id string, quiesce func(context.Context, Record) error) error {
	m.admission.Lock()
	if err := m.fenceResource(id); err != nil {
		m.admission.Unlock()
		return err
	}
	defer func() {
		m.admission.Lock()
		delete(m.retired, id)
		m.admission.Unlock()
	}()
	m.mu.Lock()
	records := make([]Record, 0, len(m.resources[id]))
	for _, record := range m.resources[id] {
		records = append(records, record)
	}
	m.mu.Unlock()
	var wait <-chan struct{}
	if work := m.resourceWork[id]; work != nil {
		for worker := range work.work {
			worker.cancel()
		}
		wait = work.done
	}
	m.admission.Unlock()
	if wait != nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-wait:
		}
	}
	for _, record := range records {
		if CleanupOwns(ctx, record.Kind, record.ID) {
			continue
		}
		if err := m.Quiesce(ctx, record.Kind, record.ID, func(ctx context.Context, current Record) error {
			if current.ResourceID != id {
				return ErrMismatch
			}
			return quiesce(ctx, current)
		}); err != nil {
			return err
		}
	}
	return nil
}

// SetBackendSettled persists destructive native cancellation before upper cleanup
// can delete its shim. Quiescing exit handlers can publish their stop normally.
func SetBackendSettled(ctx context.Context) error {
	w, _ := ctx.Value(workKey{}).(*work)
	if w == nil || !w.cleanup {
		return errors.New("backend settlement requires operation cleanup ownership")
	}
	w.entry.mu.Lock()
	defer w.entry.mu.Unlock()
	previous := w.entry.record.BackendSettled
	previousQuiesced := w.entry.record.BackendQuiesced
	w.entry.record.BackendSettled = true
	w.entry.record.BackendQuiesced = true
	if err := w.manager.save(w.entry); err != nil {
		w.entry.record.BackendSettled = previous
		w.entry.record.BackendQuiesced = previousQuiesced
		return err
	}
	if w.entry.backendDone != nil {
		close(w.entry.backendDone)
		w.entry.backendDone = nil
	}
	return nil
}

// CancelResourceBackend follows ordinary application stop and precedes disposal
// of the native sandbox owner. Quiescence alone cannot supply this receipt.
func (m *Manager) CancelResourceBackend(ctx context.Context, id string, cancel func(context.Context, Record) error) error {
	m.mu.Lock()
	records := make([]Record, 0, len(m.resources[id]))
	for _, record := range m.resources[id] {
		records = append(records, record)
	}
	m.mu.Unlock()
	for _, record := range records {
		if CleanupOwns(ctx, record.Kind, record.ID) {
			continue
		}
		if err := m.CancelBackend(ctx, record.Kind, record.ID, func(ctx context.Context, current Record) error {
			if current.ResourceID != id {
				return ErrMismatch
			}
			return cancel(ctx, current)
		}); err != nil {
			return err
		}
	}
	return nil
}
