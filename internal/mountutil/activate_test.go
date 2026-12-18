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

package mountutil

import (
	"context"
	"errors"
	"testing"

	"github.com/containerd/errdefs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/containerd/containerd/v2/core/mount"
)

type fakeManager struct {
	mount.Manager
	info        mount.ActivationInfo
	err         error
	activated   []string
	deactivated []string
}

func (f *fakeManager) Activate(_ context.Context, name string, _ []mount.Mount, opts ...mount.ActivateOpt) (mount.ActivationInfo, error) {
	var o mount.ActivateOptions
	for _, opt := range opts {
		opt(&o)
	}
	if o.Temporary {
		return mount.ActivationInfo{}, errors.New("unexpected temporary activation")
	}
	f.activated = append(f.activated, name)
	return f.info, f.err
}

func (f *fakeManager) Deactivate(_ context.Context, name string) error {
	f.deactivated = append(f.deactivated, name)
	return nil
}

func TestActivateTemp(t *testing.T) {
	ctx := context.Background()
	in := []mount.Mount{
		{Type: "erofs", Source: "/layer.erofs"},
		{Type: "format/overlay", Source: "overlay", Options: []string{"lowerdir={{ mount 0 }}"}},
	}

	t.Run("no manager", func(t *testing.T) {
		out, done, err := ActivateTemp(ctx, nil, "test", in)
		require.NoError(t, err)
		done()
		assert.Equal(t, in, out)
	})

	t.Run("not handled", func(t *testing.T) {
		mm := &fakeManager{err: errdefs.ErrNotImplemented}
		out, done, err := ActivateTemp(ctx, mm, "test", in)
		require.NoError(t, err)
		done()
		assert.Equal(t, in, out)
		assert.Empty(t, mm.deactivated)
	})

	t.Run("failure", func(t *testing.T) {
		mm := &fakeManager{err: errdefs.ErrFailedPrecondition}
		_, _, err := ActivateTemp(ctx, mm, "test", in)
		assert.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
	})

	t.Run("system mounts", func(t *testing.T) {
		system := []mount.Mount{{Type: "overlay", Source: "overlay", Options: []string{"lowerdir=/mp/0"}}}
		mm := &fakeManager{info: mount.ActivationInfo{
			Active: []mount.ActiveMount{{MountPoint: "/mp/0"}},
			System: system,
		}}
		out, done, err := ActivateTemp(ctx, mm, "test", in)
		require.NoError(t, err)
		assert.Equal(t, system, out)
		assert.Empty(t, mm.deactivated)
		done()
		assert.Equal(t, mm.activated, mm.deactivated)
	})

	t.Run("all handled", func(t *testing.T) {
		mm := &fakeManager{info: mount.ActivationInfo{
			Active: []mount.ActiveMount{{MountPoint: "/mp/0"}, {MountPoint: "/mp/1"}},
		}}
		out, done, err := ActivateTemp(ctx, mm, "test", in)
		require.NoError(t, err)
		defer done()
		assert.Equal(t, []mount.Mount{{Type: "bind", Source: "/mp/1", Options: []string{"rbind"}}}, out)
	})

	t.Run("nothing returned", func(t *testing.T) {
		mm := &fakeManager{}
		_, _, err := ActivateTemp(ctx, mm, "test", in)
		require.Error(t, err)
		assert.Equal(t, mm.activated, mm.deactivated)
	})
}
