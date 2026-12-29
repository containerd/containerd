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

package metadata

import (
	"maps"
	"slices"
	"testing"

	apitypes "github.com/containerd/containerd/api/types"
	api "github.com/containerd/containerd/v2/core/sandbox"
	"github.com/containerd/containerd/v2/pkg/protobuf/types"
	"github.com/containerd/errdefs"
	"github.com/containerd/typeurl/v2"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestSandboxCreate(t *testing.T) {
	ctx, db := testDB(t)

	store := NewSandboxStore(db)

	in := api.Sandbox{
		ID:     "1",
		Labels: map[string]string{"a": "1", "b": "2"},
		Spec:   &types.Any{TypeUrl: "1", Value: []byte{1, 2, 3}},
		Extensions: map[string]typeurl.Any{
			"ext1": &types.Any{TypeUrl: "url/1", Value: []byte{1, 2, 3}},
			"ext2": &types.Any{TypeUrl: "url/2", Value: []byte{3, 2, 1}},
		},
		Runtime: api.RuntimeOpts{
			Name:    "test",
			Options: &types.Any{TypeUrl: "url/3", Value: []byte{4, 5, 6}},
		},
		Sandboxer: "test-sandboxer",
	}

	_, err := store.Create(ctx, in)
	if err != nil {
		t.Fatal(err)
	}

	out, err := store.Get(ctx, "1")
	if err != nil {
		t.Fatal(err)
	}

	assertEqualInstances(t, in, out)
}

func TestSandboxCreateDup(t *testing.T) {
	ctx, db := testDB(t)

	store := NewSandboxStore(db)

	in := api.Sandbox{
		ID:      "1",
		Spec:    &types.Any{TypeUrl: "1", Value: []byte{1, 2, 3}},
		Runtime: api.RuntimeOpts{Name: "test"},
	}

	_, err := store.Create(ctx, in)
	if err != nil {
		t.Fatal(err)
	}

	_, err = store.Create(ctx, in)
	if !errdefs.IsAlreadyExists(err) {
		t.Fatalf("expected %+v, got %+v", errdefs.ErrAlreadyExists, err)
	}
}

func TestSandboxUpdate(t *testing.T) {
	ctx, db := testDB(t)
	store := NewSandboxStore(db)

	if _, err := store.Create(ctx, api.Sandbox{
		ID:     "2",
		Labels: map[string]string{"lbl1": "existing"},
		Spec:   &types.Any{TypeUrl: "1", Value: []byte{1}}, // will replace
		Extensions: map[string]typeurl.Any{
			"ext2": &types.Any{TypeUrl: "url2", Value: []byte{4, 5, 6}}, // will append `ext1`
		},
		Runtime:   api.RuntimeOpts{Name: "test"}, // no change
		Sandboxer: "test-sandboxer",              // no change
	}); err != nil {
		t.Fatal(err)
	}

	expectedSpec := types.Any{TypeUrl: "2", Value: []byte{3, 2, 1}}

	out, err := store.Update(ctx, api.Sandbox{
		ID:     "2",
		Labels: map[string]string{"lbl1": "new"},
		Spec:   &expectedSpec,
		Extensions: map[string]typeurl.Any{
			"ext1": &types.Any{TypeUrl: "url1", Value: []byte{1, 2}},
		},
	}, "labels.lbl1", "extensions.ext1", "spec")
	if err != nil {
		t.Fatal(err)
	}

	expected := api.Sandbox{
		ID:   "2",
		Spec: &expectedSpec,
		Labels: map[string]string{
			"lbl1": "new",
		},
		Extensions: map[string]typeurl.Any{
			"ext1": &types.Any{TypeUrl: "url1", Value: []byte{1, 2}},
			"ext2": &types.Any{TypeUrl: "url2", Value: []byte{4, 5, 6}},
		},
		Runtime:   api.RuntimeOpts{Name: "test"},
		Sandboxer: "test-sandboxer",
	}

	assertEqualInstances(t, out, expected)
}

func TestSandboxGetInvalid(t *testing.T) {
	ctx, db := testDB(t)
	store := NewSandboxStore(db)

	_, err := store.Get(ctx, "invalid_id")
	if err == nil {
		t.Fatalf("expected %+v error for invalid ID", errdefs.ErrNotFound)
	} else if !errdefs.IsNotFound(err) {
		t.Fatalf("unexpected error %T type", err)
	}
}

func TestSandboxList(t *testing.T) {
	ctx, db := testDB(t)
	store := NewSandboxStore(db)

	in := []api.Sandbox{
		{
			ID:         "1",
			Labels:     map[string]string{"test": "1"},
			Spec:       &types.Any{TypeUrl: "1", Value: []byte{1, 2, 3}},
			Extensions: map[string]typeurl.Any{"ext": &types.Any{}},
			Runtime:    api.RuntimeOpts{Name: "test"},
		},
		{
			ID:     "2",
			Labels: map[string]string{"test": "2"},
			Spec:   &types.Any{TypeUrl: "2", Value: []byte{3, 2, 1}},
			Extensions: map[string]typeurl.Any{"ext": &types.Any{
				TypeUrl: "test",
				Value:   []byte{9},
			}},
			Runtime:   api.RuntimeOpts{Name: "test"},
			Sandboxer: "test-sandboxer",
		},
	}

	for _, inst := range in {
		_, err := store.Create(ctx, inst)
		if err != nil {
			t.Fatal(err)
		}
	}

	out, err := store.List(ctx)
	if err != nil {
		t.Fatal(err)
	}

	if len(in) != len(out) {
		t.Fatalf("expected list size: %d != %d", len(in), len(out))
	}

	for i := range out {
		assertEqualInstances(t, out[i], in[i])
	}
}

func TestSandboxListWithFilter(t *testing.T) {
	ctx, db := testDB(t)
	store := NewSandboxStore(db)

	in := []api.Sandbox{
		{
			ID:         "1",
			Labels:     map[string]string{"test": "1"},
			Spec:       &types.Any{TypeUrl: "1", Value: []byte{1, 2, 3}},
			Extensions: map[string]typeurl.Any{"ext": &types.Any{}},
			Runtime:    api.RuntimeOpts{Name: "test"},
		},
		{
			ID:     "2",
			Labels: map[string]string{"test": "2"},
			Spec:   &types.Any{TypeUrl: "2", Value: []byte{3, 2, 1}},
			Extensions: map[string]typeurl.Any{"ext": &types.Any{
				TypeUrl: "test",
				Value:   []byte{9},
			}},
			Runtime:   api.RuntimeOpts{Name: "test"},
			Sandboxer: "test-sandboxer",
		},
	}

	for _, inst := range in {
		_, err := store.Create(ctx, inst)
		if err != nil {
			t.Fatal(err)
		}
	}

	out, err := store.List(ctx, "id==1")
	if err != nil {
		t.Fatal(err)
	}

	if len(out) != 1 {
		t.Fatalf("expected list to contain 1 element, got %d", len(out))
	}

	assertEqualInstances(t, out[0], in[0])
}

func TestSandboxDelete(t *testing.T) {
	ctx, db := testDB(t)

	store := NewSandboxStore(db)

	in := api.Sandbox{
		ID:      "2",
		Spec:    &types.Any{TypeUrl: "1", Value: []byte{1, 2, 3}},
		Runtime: api.RuntimeOpts{Name: "test"},
	}

	_, err := store.Create(ctx, in)
	if err != nil {
		t.Fatal(err)
	}

	err = store.Delete(ctx, "2")
	if err != nil {
		t.Fatalf("deleted failed %+v", err)
	}

	_, err = store.Get(ctx, "2")
	if !errdefs.IsNotFound(err) {
		t.Fatalf("unexpected err result: %+v != %+v", err, errdefs.ErrNotFound)
	}
}

func assertEqualInstances(t *testing.T, x, y api.Sandbox) {
	diff := cmp.Diff(x, y, compareNil, compareAny, ignoreTime)
	if diff != "" {
		t.Fatalf("x and y are different: %s", diff)
	}
}

// TestSandboxNilInterfaceRoundTrip verifies that a sandbox stored without a
// Spec or Runtime.Options round-trips back with genuinely nil interface values.
//
// compareNil (used by assertEqualInstances) treats a typed-nil pointer wrapped
// in an interface as equal to a true nil interface, so it would not catch a
// regression where ReadAny returns (*types.Any)(nil) and that typed-nil is
// stored directly in the typeurl.Any field — producing a non-nil interface
// that fails type-URL lookup at runtime.
func TestSandboxNilInterfaceRoundTrip(t *testing.T) {
	ctx, db := testDB(t)
	store := NewSandboxStore(db)

	in := api.Sandbox{
		ID:      "nil-fields",
		Runtime: api.RuntimeOpts{Name: "test"},
		// Spec and Runtime.Options are intentionally left nil.
	}

	if _, err := store.Create(ctx, in); err != nil {
		t.Fatal(err)
	}

	out, err := store.Get(ctx, "nil-fields")
	if err != nil {
		t.Fatal(err)
	}

	// Use direct interface comparison — not compareNil — to distinguish a
	// true nil interface from a typed-nil pointer wrapped in an interface.
	if out.Spec != nil {
		t.Errorf("Spec: want nil interface, got %T(%v)", out.Spec, out.Spec)
	}
	if out.Runtime.Options != nil {
		t.Errorf("Runtime.Options: want nil interface, got %T(%v)", out.Runtime.Options, out.Runtime.Options)
	}
}

func TestSandboxConfig(t *testing.T) {
	ctx, db := testDB(t)
	store := NewSandboxStore(db)

	config := &apitypes.SandboxConfig{Hostname: "pod", NetnsPath: "/var/run/netns/cni-1"}
	in := api.Sandbox{ID: "1", Runtime: api.RuntimeOpts{Name: "test"}, Config: config}
	_, err := store.Create(ctx, in)
	require.NoError(t, err)

	out, err := store.Get(ctx, "1")
	require.NoError(t, err)
	assert.True(t, proto.Equal(config, out.Config), "expected %v, got %v", config, out.Config)

	// An update that does not name the config keeps it.
	in.Config = nil
	out, err = store.Update(ctx, in, "labels")
	require.NoError(t, err)
	assert.True(t, proto.Equal(config, out.Config), "expected %v, got %v", config, out.Config)
	out, err = store.Update(ctx, in)
	require.NoError(t, err)
	assert.True(t, proto.Equal(config, out.Config), "expected %v, got %v", config, out.Config)

	// An update of the whole sandbox replaces the config.
	config = &apitypes.SandboxConfig{Hostname: "pod2"}
	in.Config = config
	out, err = store.Update(ctx, in)
	require.NoError(t, err)
	assert.True(t, proto.Equal(config, out.Config), "expected %v, got %v", config, out.Config)

	// A config without fields is kept as a config.
	empty := &apitypes.SandboxConfig{}
	in.Config = empty
	_, err = store.Update(ctx, in)
	require.NoError(t, err)
	out, err = store.Get(ctx, "1")
	require.NoError(t, err)
	assert.True(t, proto.Equal(empty, out.Config), "expected %v, got %v", empty, out.Config)

	in.Config = config
	_, err = store.Update(ctx, in, "config")
	require.NoError(t, err)
	in.Config = empty
	_, err = store.Update(ctx, in, "config")
	require.NoError(t, err)
	out, err = store.Get(ctx, "1")
	require.NoError(t, err)
	assert.True(t, proto.Equal(empty, out.Config), "expected %v, got %v", empty, out.Config)

	// A nil config removes it.
	in.Config = nil
	_, err = store.Update(ctx, in, "config")
	require.NoError(t, err)
	out, err = store.Get(ctx, "1")
	require.NoError(t, err)
	assert.Nil(t, out.Config)
}

func TestSandboxAttachments(t *testing.T) {
	ctx, db := testDB(t)
	store := NewSandboxStore(db)

	in := api.Sandbox{ID: "1", Runtime: api.RuntimeOpts{Name: "test"}}
	_, err := store.Create(ctx, in)
	require.NoError(t, err)

	attachments := &apitypes.SandboxAttachments{
		Mounts: []*apitypes.Mount{{Type: "bind", Source: "/run/sb/hosts", Target: "/etc/hosts"}},
		LinuxNamespaces: []*apitypes.LinuxNamespace{
			{Type: "ipc", Scope: apitypes.LinuxNamespace_SCOPE_SANDBOX, Path: "/run/sb/ns/ipc"},
		},
	}
	in.Attachments = attachments
	_, err = store.Update(ctx, in, "attachments")
	require.NoError(t, err)
	out, err := store.Get(ctx, "1")
	require.NoError(t, err)
	assert.True(t, proto.Equal(attachments, out.Attachments), "expected %v, got %v", attachments, out.Attachments)

	// An update that does not name the attachments keeps them.
	in.Attachments = nil
	out, err = store.Update(ctx, in, "labels")
	require.NoError(t, err)
	assert.True(t, proto.Equal(attachments, out.Attachments), "expected %v, got %v", attachments, out.Attachments)
	out, err = store.Update(ctx, in)
	require.NoError(t, err)
	assert.True(t, proto.Equal(attachments, out.Attachments), "expected %v, got %v", attachments, out.Attachments)

	// Attachments without fields are kept as attachments: the runtime
	// reported that there are none.
	empty := &apitypes.SandboxAttachments{}
	in.Attachments = empty
	_, err = store.Update(ctx, in)
	require.NoError(t, err)
	out, err = store.Get(ctx, "1")
	require.NoError(t, err)
	assert.True(t, proto.Equal(empty, out.Attachments), "expected %v, got %v", empty, out.Attachments)

	in.Attachments = attachments
	_, err = store.Update(ctx, in, "attachments")
	require.NoError(t, err)
	in.Attachments = empty
	_, err = store.Update(ctx, in, "attachments")
	require.NoError(t, err)
	out, err = store.Get(ctx, "1")
	require.NoError(t, err)
	assert.True(t, proto.Equal(empty, out.Attachments), "expected %v, got %v", empty, out.Attachments)

	// Nil attachments remove them.
	in.Attachments = nil
	_, err = store.Update(ctx, in, "attachments")
	require.NoError(t, err)
	out, err = store.Get(ctx, "1")
	require.NoError(t, err)
	assert.Nil(t, out.Attachments)
}

// TestSandboxUpdateStored checks that a later Get returns what Update stored,
// also when the update removes something.
func TestSandboxUpdateStored(t *testing.T) {
	var (
		spec = &types.Any{TypeUrl: "spec", Value: []byte{1}}
		ext1 = &types.Any{TypeUrl: "url1", Value: []byte{1}}
		ext2 = &types.Any{TypeUrl: "url2", Value: []byte{2}}
		opts = &types.Any{TypeUrl: "opts", Value: []byte{3}}
	)

	for _, tc := range []struct {
		name       string
		update     api.Sandbox
		fieldpaths []string
		check      func(t *testing.T, stored api.Sandbox)
	}{
		{
			name:       "replace extensions",
			update:     api.Sandbox{Extensions: map[string]typeurl.Any{"ext1": ext1}},
			fieldpaths: []string{"extensions"},
			check: func(t *testing.T, stored api.Sandbox) {
				assert.Equal(t, []string{"ext1"}, slices.Collect(maps.Keys(stored.Extensions)))
			},
		},
		{
			name:       "clear extensions",
			fieldpaths: []string{"extensions"},
			check: func(t *testing.T, stored api.Sandbox) {
				assert.Empty(t, stored.Extensions)
			},
		},
		{
			name:       "remove one extension",
			fieldpaths: []string{"extensions.ext2"},
			check: func(t *testing.T, stored api.Sandbox) {
				assert.Equal(t, []string{"ext1"}, slices.Collect(maps.Keys(stored.Extensions)))
			},
		},
		{
			name: "replace extensions, some without a value",
			update: api.Sandbox{Extensions: map[string]typeurl.Any{
				"ext1": ext1,
				"ext2": nil,
				"ext3": (*types.Any)(nil),
			}},
			fieldpaths: []string{"extensions"},
			check: func(t *testing.T, stored api.Sandbox) {
				assert.Equal(t, []string{"ext1"}, slices.Collect(maps.Keys(stored.Extensions)))
			},
		},
		{
			name:       "remove one extension with a nil pointer",
			update:     api.Sandbox{Extensions: map[string]typeurl.Any{"ext2": (*types.Any)(nil)}},
			fieldpaths: []string{"extensions.ext2"},
			check: func(t *testing.T, stored api.Sandbox) {
				assert.Equal(t, []string{"ext1"}, slices.Collect(maps.Keys(stored.Extensions)))
			},
		},
		{
			name:       "clear spec",
			fieldpaths: []string{"spec"},
			check: func(t *testing.T, stored api.Sandbox) {
				assert.Nil(t, stored.Spec)
			},
		},
		{
			// A nil pointer is what a request over gRPC has for an unset
			// spec or for unset runtime options.
			name:       "clear spec with a nil pointer",
			update:     api.Sandbox{Spec: (*types.Any)(nil)},
			fieldpaths: []string{"spec"},
			check: func(t *testing.T, stored api.Sandbox) {
				// assert.Nil also accepts a nil pointer in the interface.
				assert.True(t, stored.Spec == nil, "got %T(%v)", stored.Spec, stored.Spec)
			},
		},
		{
			name:       "clear runtime options with a nil pointer",
			update:     api.Sandbox{Runtime: api.RuntimeOpts{Name: "test", Options: (*types.Any)(nil)}},
			fieldpaths: []string{"runtime"},
			check: func(t *testing.T, stored api.Sandbox) {
				assert.True(t, stored.Runtime.Options == nil, "got %T(%v)", stored.Runtime.Options, stored.Runtime.Options)
			},
		},
		{
			name:       "clear runtime options",
			update:     api.Sandbox{Runtime: api.RuntimeOpts{Name: "test"}},
			fieldpaths: []string{"runtime"},
			check: func(t *testing.T, stored api.Sandbox) {
				assert.Equal(t, "test", stored.Runtime.Name)
				assert.Nil(t, stored.Runtime.Options)
			},
		},
		{
			name:   "all fields",
			update: api.Sandbox{Runtime: api.RuntimeOpts{Name: "test"}},
			check: func(t *testing.T, stored api.Sandbox) {
				assert.Empty(t, stored.Labels)
				assert.Empty(t, stored.Extensions)
				assert.Nil(t, stored.Spec)
				assert.Nil(t, stored.Runtime.Options)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, db := testDB(t)
			store := NewSandboxStore(db)

			_, err := store.Create(ctx, api.Sandbox{
				ID:         "1",
				Labels:     map[string]string{"lbl1": "existing"},
				Spec:       spec,
				Extensions: map[string]typeurl.Any{"ext1": ext1, "ext2": ext2},
				Runtime:    api.RuntimeOpts{Name: "test", Options: opts},
			})
			require.NoError(t, err)

			tc.update.ID = "1"
			extensions := len(tc.update.Extensions)
			updated, err := store.Update(ctx, tc.update, tc.fieldpaths...)
			require.NoError(t, err)
			assert.Len(t, tc.update.Extensions, extensions, "Update changed the extensions of its argument")

			stored, err := store.Get(ctx, "1")
			require.NoError(t, err)

			tc.check(t, stored)
			// Update returns a nil map where Get returns an empty one.
			diff := cmp.Diff(updated, stored, compareNil, compareAny, ignoreTime, cmpopts.EquateEmpty())
			assert.Empty(t, diff, "Update returned a different sandbox than Get")
		})
	}
}

func TestSandboxUpdateRuntimeName(t *testing.T) {
	for name, fieldpaths := range map[string][]string{
		"all fields": nil,
		"runtime":    {"runtime"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, db := testDB(t)
			store := NewSandboxStore(db)

			_, err := store.Create(ctx, api.Sandbox{ID: "1", Runtime: api.RuntimeOpts{Name: "test"}})
			require.NoError(t, err)

			_, err = store.Update(ctx, api.Sandbox{ID: "1", Runtime: api.RuntimeOpts{Name: "other"}}, fieldpaths...)
			require.ErrorIs(t, err, errdefs.ErrInvalidArgument)

			stored, err := store.Get(ctx, "1")
			require.NoError(t, err)
			assert.Equal(t, "test", stored.Runtime.Name)
		})
	}
}
