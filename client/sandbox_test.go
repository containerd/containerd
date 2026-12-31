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

package client

import (
	"context"
	"errors"
	"testing"

	"github.com/containerd/errdefs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	api "github.com/containerd/containerd/v2/core/sandbox"
	"github.com/containerd/containerd/v2/pkg/namespaces"
)

// checkSandboxContext returns an error for a context that the real store and
// the real controllers do not accept.
func checkSandboxContext(ctx context.Context) error {
	if _, err := namespaces.NamespaceRequired(ctx); err != nil {
		return err
	}
	return ctx.Err()
}

// fakeSandboxStore keeps sandbox records in memory.
type fakeSandboxStore struct {
	api.Store
	records   map[string]api.Sandbox
	deleteErr error
}

func (s *fakeSandboxStore) Create(ctx context.Context, sb api.Sandbox) (api.Sandbox, error) {
	if err := checkSandboxContext(ctx); err != nil {
		return api.Sandbox{}, err
	}
	if _, ok := s.records[sb.ID]; ok {
		return api.Sandbox{}, errdefs.ErrAlreadyExists
	}
	s.records[sb.ID] = sb
	return sb, nil
}

func (s *fakeSandboxStore) Get(_ context.Context, id string) (api.Sandbox, error) {
	sb, ok := s.records[id]
	if !ok {
		return api.Sandbox{}, errdefs.ErrNotFound
	}
	return sb, nil
}

func (s *fakeSandboxStore) Delete(ctx context.Context, id string) error {
	if err := checkSandboxContext(ctx); err != nil {
		return err
	}
	if s.deleteErr != nil {
		return s.deleteErr
	}
	if _, ok := s.records[id]; !ok {
		return errdefs.ErrNotFound
	}
	delete(s.records, id)
	return nil
}

// fakeSandboxController keeps the IDs of the sandboxes that it runs.
type fakeSandboxController struct {
	api.Controller
	running   map[string]bool
	create    func(id string) error
	statusErr error
}

func (c *fakeSandboxController) Create(_ context.Context, sb api.Sandbox, _ ...api.CreateOpt) error {
	if c.create != nil {
		return c.create(sb.ID)
	}
	c.running[sb.ID] = true
	return nil
}

func (c *fakeSandboxController) Status(ctx context.Context, id string, _ bool) (api.ControllerStatus, error) {
	if err := checkSandboxContext(ctx); err != nil {
		return api.ControllerStatus{}, err
	}
	if c.statusErr != nil {
		return api.ControllerStatus{}, c.statusErr
	}
	if !c.running[id] {
		return api.ControllerStatus{}, errdefs.ErrNotFound
	}
	return api.ControllerStatus{SandboxID: id}, nil
}

func (c *fakeSandboxController) Shutdown(_ context.Context, id string) error {
	delete(c.running, id)
	return nil
}

func newSandboxTestClient(controllers map[string]api.Controller) (*Client, *fakeSandboxStore) {
	store := &fakeSandboxStore{records: map[string]api.Sandbox{}}
	c := &Client{services: services{sandboxStore: store, sandboxers: controllers}}
	c.defaults.sandboxer = "default"
	return c, store
}

func TestNewSandboxCreateFails(t *testing.T) {
	var (
		errCreate = errors.New("create failed")
		errDelete = errors.New("delete failed")
	)

	for _, tc := range []struct {
		name string
		// running is whether the controller has the sandbox after Create.
		running    bool
		cancel     bool
		createErr  error
		statusErr  error
		deleteErr  error
		noRecord   bool // removed by another caller
		wantRecord bool
		wantMsg    string
	}{
		{
			name:      "not created",
			createErr: errCreate,
		},
		{
			name:      "not created and context canceled",
			cancel:    true,
			createErr: errCreate,
		},
		{
			name:       "canceled",
			cancel:     true,
			createErr:  context.Canceled,
			wantRecord: true,
			wantMsg:    "the sandboxer may still be creating it",
		},
		{
			name:       "timed out",
			createErr:  context.DeadlineExceeded,
			wantRecord: true,
			wantMsg:    "the sandboxer may still be creating it",
		},
		{
			name:       "connection lost",
			createErr:  errdefs.ErrUnavailable,
			wantRecord: true,
			wantMsg:    "the sandboxer may still be creating it",
		},
		{
			name:       "created",
			running:    true,
			createErr:  errCreate,
			wantRecord: true,
			wantMsg:    "the sandboxer reports a status for it",
		},
		{
			name:       "created and context canceled",
			running:    true,
			cancel:     true,
			createErr:  errCreate,
			wantRecord: true,
			wantMsg:    "the sandboxer reports a status for it",
		},
		{
			name:       "status unknown",
			createErr:  errCreate,
			statusErr:  errdefs.ErrUnavailable,
			wantRecord: true,
			wantMsg:    "failed to get its status: unavailable",
		},
		{
			name:       "record not deleted",
			createErr:  errCreate,
			deleteErr:  errDelete,
			wantRecord: true,
			wantMsg:    "failed to delete it: delete failed",
		},
		{
			name:      "record already deleted",
			createErr: errCreate,
			noRecord:  true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(namespaces.WithNamespace(t.Context(), "test"))
			defer cancel()

			def := &fakeSandboxController{running: map[string]bool{}}
			ctrl := &fakeSandboxController{running: map[string]bool{}, statusErr: tc.statusErr}
			c, store := newSandboxTestClient(map[string]api.Controller{"default": def, "other": ctrl})
			store.deleteErr = tc.deleteErr
			ctrl.create = func(id string) error {
				if tc.noRecord {
					delete(store.records, id)
				}
				if tc.running {
					ctrl.running[id] = true
				}
				if tc.cancel {
					cancel()
				}
				return tc.createErr
			}

			_, err := c.NewSandbox(ctx, "sb", WithSandboxer("other"))
			require.ErrorIs(t, err, tc.createErr)
			assert.ErrorContains(t, err, "with other sandboxer")

			if tc.wantMsg != "" {
				assert.ErrorContains(t, err, tc.wantMsg)
			} else {
				assert.NotContains(t, err.Error(), "kept in store")
			}

			assert.Equal(t, tc.wantRecord, len(store.records) == 1, "records: %v", store.records)
			assert.Equal(t, tc.running, ctrl.running["sb"], "running")
		})
	}
}

// TestNewSandboxCreateFailsShutdown checks that a sandbox that NewSandbox kept
// can be removed, and that its ID can be used again.
func TestNewSandboxCreateFailsShutdown(t *testing.T) {
	ctx := namespaces.WithNamespace(t.Context(), "test")
	def := &fakeSandboxController{running: map[string]bool{}}
	ctrl := &fakeSandboxController{running: map[string]bool{}}
	ctrl.create = func(id string) error {
		ctrl.running[id] = true
		return errors.New("create failed")
	}
	c, store := newSandboxTestClient(map[string]api.Controller{"default": def, "other": ctrl})

	_, err := c.NewSandbox(ctx, "sb", WithSandboxer("other"))
	require.ErrorContains(t, err, "kept in store")
	assert.True(t, ctrl.running["sb"], "NewSandbox shut the sandbox down")

	sb, err := c.LoadSandbox(ctx, "sb")
	require.NoError(t, err)
	require.NoError(t, sb.Shutdown(ctx))
	assert.Empty(t, ctrl.running)
	assert.Empty(t, store.records)

	ctrl.create = nil
	_, err = c.NewSandbox(ctx, "sb", WithSandboxer("other"))
	require.NoError(t, err)
}

// TestNewSandboxCreatedLate checks that a sandbox that the sandboxer creates
// after NewSandbox returned still has a record, so that it can be removed.
func TestNewSandboxCreatedLate(t *testing.T) {
	ctx := namespaces.WithNamespace(t.Context(), "test")
	ctrl := &fakeSandboxController{running: map[string]bool{}}
	ctrl.create = func(string) error { return context.DeadlineExceeded }
	c, store := newSandboxTestClient(map[string]api.Controller{"default": ctrl})

	_, err := c.NewSandbox(ctx, "sb")
	require.ErrorIs(t, err, context.DeadlineExceeded)

	// The sandboxer did not see the timeout.
	ctrl.running["sb"] = true

	sb, err := c.LoadSandbox(ctx, "sb")
	require.NoError(t, err)
	require.NoError(t, sb.Shutdown(ctx))
	assert.Empty(t, ctrl.running)
	assert.Empty(t, store.records)
}

func TestNewSandboxSandboxer(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts []NewSandboxOpts
		want string
	}{
		{name: "none", want: "default"},
		{name: "empty", opts: []NewSandboxOpts{WithSandboxer("")}, want: "default"},
		{name: "other", opts: []NewSandboxOpts{WithSandboxer("other")}, want: "other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			running := map[string]map[string]bool{"default": {}, "other": {}}
			c, store := newSandboxTestClient(map[string]api.Controller{
				"default": &fakeSandboxController{running: running["default"]},
				"other":   &fakeSandboxController{running: running["other"]},
			})

			sb, err := c.NewSandbox(namespaces.WithNamespace(t.Context(), "test"), "sb", tc.opts...)
			require.NoError(t, err)

			assert.Equal(t, tc.want, sb.Metadata().Sandboxer)
			assert.Equal(t, tc.want, store.records["sb"].Sandboxer)
			for name, ids := range running {
				assert.Equal(t, name == tc.want, ids["sb"], "created by %s", name)
			}
		})
	}
}
