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

package unpack

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"runtime"
	"syscall"
	"testing"

	"github.com/containerd/errdefs"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"

	"github.com/containerd/containerd/v2/core/diff"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/core/images/imagetest"
	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/core/snapshots"
)

func TestLayerError(t *testing.T) {
	const root = "/srv/containerd state,snapshots/17/fs"
	entry := &fs.PathError{Op: "mkparent", Path: root + "/entry", Err: syscall.ENOTDIR}
	mountReason := "not a directory"
	if runtime.GOOS == "windows" {
		// Windows aliases ENOTDIR to ERROR_PATH_NOT_FOUND, which matches fs.ErrNotExist.
		mountReason = "no such file or directory"
	}
	layer := digest.FromString("layer")
	for _, tc := range []struct {
		description string
		cause       error
		expected    string
	}{
		{"mount callback", fmt.Errorf("mount callback failed on %s: %w", root, entry), mountReason},
		{"link paths", &os.LinkError{Op: "link", Old: root, New: root + "/new", Err: fs.ErrPermission}, "permission denied"},
		{"overlay options", errors.New("lowerdir=/a/fs:/b/fs,upperdir=/c/fs,workdir=/d/work"), "unpack failed"},
		{"unknown plugin text", errors.New("unexpected file name"), "unpack failed"},
		{"missing file", fs.ErrNotExist, "no such file or directory"},
		{"existing file", fs.ErrExist, "file exists"},
		{"storage full", syscall.ENOSPC, "no space left on device"},
		{"read only", syscall.EROFS, "read-only file system"},
		{"classified failure", fmt.Errorf("stat %s: %w", root, errdefs.ErrNotFound), "not found"},
		{"cancelled", context.Canceled, "context canceled"},
		{"timeout", context.DeadlineExceeded, "context deadline exceeded"},
	} {
		t.Run(tc.description, func(t *testing.T) {
			got := layerError(t.Context(), "failed to extract layer", layer, tc.cause)
			require.EqualError(t, got, "failed to extract layer "+layer.String()+": "+tc.expected)
			require.ErrorIs(t, got, tc.cause)
			require.Equal(t, errdefs.Resolve(tc.cause), errdefs.Resolve(got))
			if errors.Is(tc.cause, entry) {
				original, ok := errors.AsType[*fs.PathError](got)
				require.True(t, ok)
				require.Same(t, entry, original)
			}
		})
	}
	for _, d := range []digest.Digest{"", "sha256:/srv/state/file"} {
		require.EqualError(t, layerError(t.Context(), "failed to extract layer", d, fs.ErrPermission), "failed to extract layer: permission denied")
	}
}

type failingSnapshotter struct {
	snapshots.Snapshotter
	prepare, stat, commit error
	attempts              int
}

func (s *failingSnapshotter) Prepare(context.Context, string, string, ...snapshots.Opt) ([]mount.Mount, error) {
	s.attempts++
	return nil, s.prepare
}

func (s *failingSnapshotter) Stat(context.Context, string) (snapshots.Info, error) {
	return snapshots.Info{}, s.stat
}

func (s *failingSnapshotter) Commit(context.Context, string, string, ...snapshots.Opt) error {
	return s.commit
}
func (s *failingSnapshotter) Remove(context.Context, string) error { return nil }

type layerApplier struct {
	digest digest.Digest
	err    error
}

func (a layerApplier) Apply(context.Context, ocispec.Descriptor, []mount.Mount, ...diff.ApplyOpt) (ocispec.Descriptor, error) {
	return ocispec.Descriptor{Digest: a.digest}, a.err
}

func TestUnpackFailureMessages(t *testing.T) {
	layer := layerDesc("layer")
	id := digest.FromString("diff")
	failure := fmt.Errorf("open /srv/private/file: %w", fs.ErrPermission)
	for _, tc := range []struct {
		description                  string
		prepare, stat, apply, commit error
		attempts                     int
		expected                     string
	}{
		{"stat", errdefs.ErrAlreadyExists, failure, nil, nil, 1, "failed to stat snapshot for layer " + layer.Digest.String() + ": permission denied"},
		{"prepare", failure, nil, nil, nil, 1, "failed to prepare snapshot for layer " + layer.Digest.String() + ": permission denied"},
		{"retry exhausted", errdefs.ErrAlreadyExists, errdefs.ErrNotFound, nil, nil, 3, "failed to prepare snapshot for layer " + layer.Digest.String() + ": already exists"},
		{"commit", nil, nil, nil, failure, 1, "failed to commit snapshot for layer " + layer.Digest.String() + ": permission denied"},
		{"apply", nil, nil, failure, nil, 1, "failed to extract layer " + layer.Digest.String() + ": permission denied"},
	} {
		t.Run(tc.description, func(t *testing.T) {
			ctx := t.Context()
			cs := imagetest.NewContentStore(ctx, t)
			sn := &failingSnapshotter{prepare: tc.prepare, stat: tc.stat, commit: tc.commit}
			u, err := NewUnpacker(ctx, cs.Store, WithUnpackPlatform(Platform{
				Snapshotter: sn, SnapshotterKey: "private-snapshotter", Applier: layerApplier{id, tc.apply},
			}))
			require.NoError(t, err)
			fetch := images.HandlerFunc(func(context.Context, ocispec.Descriptor) ([]ocispec.Descriptor, error) { return nil, nil })
			err = u.unpack(fetch, configDesc(cs, id), []ocispec.Descriptor{layer})
			require.EqualError(t, err, tc.expected)
			require.Equal(t, tc.attempts, sn.attempts)
		})
	}
}
