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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"

	"github.com/containerd/errdefs"
)

type gateRecord struct {
	Version   int  `json:"version"`
	Armed     bool `json:"armed"`
	Fenced    bool `json:"fenced"`
	Active    int  `json:"active"`
	Uncertain bool `json:"uncertain"`
}

// Gate joins every task mutation, including ordinary work without an operation
// ID. Persistent tracking starts before the first Pod operation is dispatched.
type Gate struct {
	mu             sync.Mutex
	directory      string
	directoryReady bool
	armedDurable   bool
	record         gateRecord
	active         map[*gateCall]struct{}
	done           chan struct{}
}

type gateCall struct {
	gate       *Gate
	dispatched atomic.Bool
	settled    atomic.Bool
}

type gateKey struct{}

func NewGate(directory string) (*Gate, error) {
	if !filepath.IsAbs(directory) {
		return nil, errors.New("shim admission directory must be absolute")
	}
	g := &Gate{directory: filepath.Clean(directory), record: gateRecord{Version: 1}, active: make(map[*gateCall]struct{})}
	file, err := os.Open(filepath.Join(g.directory, "gate.json"))
	if os.IsNotExist(err) {
		return g, nil
	}
	if err != nil {
		return nil, err
	}
	data, readErr := io.ReadAll(io.LimitReader(file, 4097))
	if err := errors.Join(readErr, file.Close()); err != nil {
		return nil, err
	}
	if len(data) > 4096 {
		return nil, errors.New("shim admission record exceeds size limit")
	}
	if err := json.Unmarshal(data, &g.record); err != nil {
		return nil, err
	}
	if g.record.Version != 1 || g.record.Active < 0 || (!g.record.Armed && (g.record.Fenced || g.record.Active > 0 || g.record.Uncertain)) {
		return nil, errors.New("invalid shim admission record")
	}
	if g.record.Active > 0 {
		g.record.Uncertain = true
		g.record.Active = 0
	}
	return g, nil
}

func (g *Gate) persist() error {
	if !g.directoryReady {
		if err := makeDurableDirectory(g.directory); err != nil {
			return err
		}
		g.directoryReady = true
	}
	file, err := os.CreateTemp(g.directory, ".gate-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	g.record.Active = len(g.active)
	if err = json.NewEncoder(file).Encode(g.record); err == nil {
		err = file.Sync()
	}
	if err := errors.Join(err, file.Close()); err != nil {
		g.armedDurable = false
		return err
	}
	if err := os.Rename(file.Name(), filepath.Join(g.directory, "gate.json")); err != nil {
		g.armedDurable = false
		return err
	}
	dir, err := os.Open(g.directory)
	if err != nil {
		g.armedDurable = false
		return err
	}
	if err := errors.Join(dir.Sync(), dir.Close()); err != nil {
		g.armedDurable = false
		return err
	}
	g.armedDurable = true
	return nil
}

// Arm records calls admitted before Pod checkpoint/restore was first used.
func (g *Gate) Arm() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.record.Fenced {
		return fmt.Errorf("sandbox task admission is retired: %w", errdefs.ErrFailedPrecondition)
	}
	g.record.Armed = true
	if !g.armedDurable {
		if err := g.persist(); err != nil {
			return err
		}
	}
	if g.record.Uncertain {
		return fmt.Errorf("sandbox has unconfirmed native work: %w", errdefs.ErrFailedPrecondition)
	}
	return nil
}

// Begin preserves the caller context. Callers that may panic should use Run.
func (g *Gate) Begin(ctx context.Context) (context.Context, func(error) error, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if g.record.Fenced {
		return nil, nil, fmt.Errorf("sandbox task admission is retired: %w", errdefs.ErrFailedPrecondition)
	}
	call := &gateCall{gate: g}
	if len(g.active) == 0 {
		g.done = make(chan struct{})
	}
	g.active[call] = struct{}{}
	if g.record.Armed {
		if err := g.persist(); err != nil {
			delete(g.active, call)
			if len(g.active) == 0 {
				close(g.done)
				g.done = nil
			}
			return nil, nil, err
		}
	}
	var once sync.Once
	var finishErr error
	finish := func(err error) error {
		once.Do(func() {
			g.mu.Lock()
			defer g.mu.Unlock()
			delete(g.active, call)
			if err != nil && call.dispatched.Load() && !call.settled.Load() {
				g.record.Uncertain = true
			}
			if g.record.Armed {
				finishErr = g.persist()
			}
			if len(g.active) == 0 {
				close(g.done)
				g.done = nil
			}
		})
		return finishErr
	}
	return context.WithValue(ctx, gateKey{}, call), finish, nil
}

func (g *Gate) Run(ctx context.Context, fn func(context.Context) error) (retErr error) {
	ctx, finish, err := g.Begin(ctx)
	if err != nil {
		return err
	}
	completed := false
	defer func() {
		if !completed {
			call := ctx.Value(gateKey{}).(*gateCall)
			call.dispatched.Store(true)
			call.settled.Store(false)
			_ = finish(errors.New("native admission owner did not return"))
		}
	}()
	retErr = fn(ctx)
	completed = true
	return errors.Join(retErr, finish(retErr))
}

func MarkDispatched(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if call, _ := ctx.Value(gateKey{}).(*gateCall); call != nil {
		call.gate.mu.Lock()
		defer call.gate.mu.Unlock()
		if _, active := call.gate.active[call]; !active {
			return fmt.Errorf("native admission owner has returned: %w", errdefs.ErrFailedPrecondition)
		}
		call.settled.Store(false)
		call.dispatched.Store(true)
	}
	return nil
}

// MarkSettled requires authoritative cleanup of every native effect of this call.
func MarkSettled(ctx context.Context) {
	if call, _ := ctx.Value(gateKey{}).(*gateCall); call != nil {
		call.settled.Store(true)
	}
}

// NativeWorkSettled identifies validation-only failures or explicitly completed
// teardown. A context without admission ownership supplies no such evidence.
func NativeWorkSettled(ctx context.Context) bool {
	call, _ := ctx.Value(gateKey{}).(*gateCall)
	return call != nil && (!call.dispatched.Load() || call.settled.Load())
}

func (g *Gate) FenceAndWait(ctx context.Context) error {
	g.mu.Lock()
	g.record.Armed = true
	g.record.Fenced = true
	err := g.persist()
	done := g.done
	g.mu.Unlock()
	if err != nil {
		return err
	}
	if done != nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-done:
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.record.Uncertain {
		return fmt.Errorf("sandbox native completion is unconfirmed: %w", errdefs.ErrFailedPrecondition)
	}
	return g.persist()
}
