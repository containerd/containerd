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

import "context"

type resourceWork struct{ cancel context.CancelFunc }
type resourceEntry struct {
	work map[*resourceWork]struct{}
	done chan struct{}
}

// AttachResource joins ordinary container creation and starts without treating
// cold restarts as checkpoint adoption. Retirement cannot overtake their writes.
func (m *Manager) AttachResource(ctx context.Context, id string, fn func(context.Context) error) error {
	m.admission.Lock()
	if err := m.resourceRetired(id); err != nil {
		m.admission.Unlock()
		return err
	}
	if err := ctx.Err(); err != nil {
		m.admission.Unlock()
		return err
	}
	child, cancel := context.WithCancel(ctx)
	worker := &resourceWork{cancel: cancel}
	entry := m.resourceWork[id]
	if entry == nil {
		entry = &resourceEntry{work: make(map[*resourceWork]struct{}), done: make(chan struct{})}
		m.resourceWork[id] = entry
	}
	entry.work[worker] = struct{}{}
	m.admission.Unlock()
	defer func() {
		cancel()
		m.admission.Lock()
		delete(entry.work, worker)
		if len(entry.work) == 0 {
			close(entry.done)
			delete(m.resourceWork, id)
		}
		m.admission.Unlock()
	}()
	return fn(child)
}
