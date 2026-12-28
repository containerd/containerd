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
	records map[string]api.Sandbox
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

// fakeSandboxController keeps the IDs of the sandboxes that it runs.
type fakeSandboxController struct {
	api.Controller
	running map[string]bool
}

func (c *fakeSandboxController) Create(_ context.Context, sb api.Sandbox, _ ...api.CreateOpt) error {
	c.running[sb.ID] = true
	return nil
}

func newSandboxTestClient(controllers map[string]api.Controller) (*Client, *fakeSandboxStore) {
	store := &fakeSandboxStore{records: map[string]api.Sandbox{}}
	c := &Client{services: services{sandboxStore: store, sandboxers: controllers}}
	c.defaults.sandboxer = "default"
	return c, store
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
