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

package diff

import (
	"context"
	"testing"

	diffapi "github.com/containerd/containerd/api/services/diff/v1"
	"github.com/containerd/containerd/api/types"
	"github.com/containerd/errdefs"
	"github.com/containerd/errdefs/pkg/errgrpc"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/containerd/containerd/v2/core/diff"
	"github.com/containerd/containerd/v2/core/mount"
)

type fakeDiffer struct {
	applied     ocispec.Descriptor
	applyCalled bool
}

func (f *fakeDiffer) Apply(context.Context, ocispec.Descriptor, []mount.Mount, ...diff.ApplyOpt) (ocispec.Descriptor, error) {
	f.applyCalled = true
	return f.applied, nil
}

func (f *fakeDiffer) Compare(context.Context, []mount.Mount, []mount.Mount, ...diff.Opt) (ocispec.Descriptor, error) {
	return ocispec.Descriptor{}, errdefs.ErrNotImplemented
}

func TestLocalApplyReadOnlyMounts(t *testing.T) {
	ctx := context.Background()
	layerDigest := digest.FromString("layer")
	appliedDesc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageLayer,
		Digest:    digest.FromString("applied"),
		Size:      42,
	}

	testCases := []struct {
		name            string
		mounts          []mount.Mount
		wantPrecondFail bool
	}{
		{
			name: "read-only bind mount",
			mounts: []mount.Mount{
				{Type: "bind", Source: "/cache/snapshots/1/fs", Options: []string{"ro", "rbind"}},
			},
			wantPrecondFail: true,
		},
		{
			name: "read-only overlay with upperdir from bindToOverlay",
			mounts: []mount.Mount{
				{Type: "overlay", Source: "overlay", Options: []string{"ro", "upperdir=/cache/snapshots/1/fs"}},
			},
			wantPrecondFail: true,
		},
		{
			name: "read-only overlay without upperdir",
			mounts: []mount.Mount{
				{Type: "overlay", Source: "overlay", Options: []string{"lowerdir=/cache/2/fs:/cache/1/fs", "ro"}},
			},
			wantPrecondFail: true,
		},
		{
			name: "read-only erofs mount",
			mounts: []mount.Mount{
				{Type: "erofs", Source: "/cache/layer.erofs", Options: []string{"loop"}},
			},
			wantPrecondFail: true,
		},
		{
			name: "read-only top mount over read-only lower mount",
			mounts: []mount.Mount{
				{Type: "erofs", Source: "/cache/1.erofs", Options: []string{"ro", "loop"}},
				{Type: "format/mkdir/overlay", Source: "overlay", Options: []string{"lowerdir={{ overlay 0 }}", "ro"}},
			},
			wantPrecondFail: true,
		},
		{
			name: "writable overlay top mount over read-only lower mount",
			mounts: []mount.Mount{
				{Type: "erofs", Source: "/cache/1.erofs", Options: []string{"ro", "loop"}},
				{Type: "format/mkdir/overlay", Source: "overlay", Options: []string{"lowerdir={{ mount 0 }}", "upperdir=/primary/2/fs", "workdir=/primary/2/work"}},
			},
			wantPrecondFail: false,
		},
		{
			name: "writable bind top mount over read-only lower mount",
			mounts: []mount.Mount{
				{Type: "bind", Source: "/cache/snapshots/1/fs", Options: []string{"ro", "rbind"}},
				{Type: "bind", Source: "/primary/snapshots/2/fs", Options: []string{"rw", "rbind"}},
			},
			wantPrecondFail: false,
		},
		{
			name: "writable single bind mount",
			mounts: []mount.Mount{
				{Type: "bind", Source: "/primary/snapshots/1/fs", Options: []string{"rw", "rbind"}},
			},
			wantPrecondFail: false,
		},
		{
			name: "writable single overlay mount",
			mounts: []mount.Mount{
				{Type: "overlay", Source: "overlay", Options: []string{"lowerdir=/cache/1/fs", "upperdir=/primary/2/fs", "workdir=/primary/2/work"}},
			},
			wantPrecondFail: false,
		},
		{
			name: "writable root bind with read-only submount",
			mounts: []mount.Mount{
				{Type: "bind", Source: "/primary/snapshots/1/fs", Options: []string{"rw", "rbind"}},
				{Type: "bind", Source: "/host/config", Target: "etc/config", Options: []string{"ro", "rbind"}},
			},
			wantPrecondFail: false,
		},
		{
			name: "read-only root bind with writable submount",
			mounts: []mount.Mount{
				{Type: "bind", Source: "/cache/snapshots/1/fs", Options: []string{"ro", "rbind"}},
				{Type: "bind", Source: "/primary/tmp", Target: "tmp", Options: []string{"rw", "rbind"}},
			},
			wantPrecondFail: true,
		},
		{
			name: "single bind with ro then rw is writable",
			mounts: []mount.Mount{
				{Type: "bind", Source: "/primary/snapshots/1/fs", Options: []string{"ro", "rw", "rbind"}},
			},
			wantPrecondFail: false,
		},
		{
			name: "single bind with rw then ro is read-only",
			mounts: []mount.Mount{
				{Type: "bind", Source: "/cache/snapshots/1/fs", Options: []string{"rw", "ro", "rbind"}},
			},
			wantPrecondFail: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			fd := &fakeDiffer{applied: appliedDesc}
			svc := &local{differs: []differ{fd}}

			resp, err := svc.Apply(ctx, &diffapi.ApplyRequest{
				Diff: &types.Descriptor{
					MediaType: ocispec.MediaTypeImageLayerGzip,
					Digest:    layerDigest.String(),
					Size:      1,
				},
				Mounts: mount.ToProto(tc.mounts),
			})
			if tc.wantPrecondFail {
				require.Error(t, err)
				assert.Equal(t, codes.FailedPrecondition, status.Code(err))
				assert.ErrorIs(t, errgrpc.ToNative(err), errdefs.ErrFailedPrecondition)
				assert.False(t, fd.applyCalled, "differ must not be called for a read-only top mount")
				assert.Nil(t, resp)
				return
			}

			require.NoError(t, err)
			assert.True(t, fd.applyCalled, "differ must be called for a writable top mount")
			require.NotNil(t, resp)
			require.NotNil(t, resp.Applied)
			assert.Equal(t, appliedDesc.Digest.String(), resp.Applied.Digest)
		})
	}
}
