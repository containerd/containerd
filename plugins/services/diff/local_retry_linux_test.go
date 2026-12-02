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
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	diffapi "github.com/containerd/containerd/api/services/diff/v1"
	"github.com/containerd/errdefs"
	digest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"

	"github.com/containerd/containerd/v2/core/content"
	corediff "github.com/containerd/containerd/v2/core/diff"
	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/pkg/labels"
	"github.com/containerd/containerd/v2/pkg/oci"
	"github.com/containerd/containerd/v2/pkg/testutil"
	contentlocal "github.com/containerd/containerd/v2/plugins/content/local"
	"github.com/containerd/containerd/v2/plugins/diff/overlay"
	"github.com/containerd/containerd/v2/plugins/diff/walking"
)

type retryLabelStore map[digest.Digest]map[string]string

func (s retryLabelStore) Get(d digest.Digest) (map[string]string, error) {
	return s[d], nil
}

func (s retryLabelStore) Set(d digest.Digest, values map[string]string) error {
	s[d] = values
	return nil
}

func (s retryLabelStore) Update(d digest.Digest, values map[string]string) (map[string]string, error) {
	if s[d] == nil {
		s[d] = make(map[string]string)
	}
	for k, v := range values {
		if v == "" {
			delete(s[d], k)
		} else {
			s[d][k] = v
		}
	}
	return s[d], nil
}

type retryDiffer struct {
	corediff.Comparer
	corediff.Applier
}

type observedRetryDiffer struct {
	retryDiffer
	afterCompare func(error)
}

func (d observedRetryDiffer) Compare(ctx context.Context, lower, upper []mount.Mount, opts ...corediff.Opt) (ocispec.Descriptor, error) {
	desc, err := d.Comparer.Compare(ctx, lower, upper, opts...)
	d.afterCompare(err)
	return desc, err
}

// Test the actual service fallback, including a partially written compressed
// ingest with a caller-supplied reference. The second comparer must reopen and
// truncate that ingest rather than append to the abandoned archive.
func TestDiffRetriesPartialOverlayOutput(t *testing.T) {
	testutil.RequiresRoot(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	lower := t.TempDir()
	root := t.TempDir()
	upper, work := filepath.Join(root, "upper"), filepath.Join(root, "work")
	require.NoError(t, os.Mkdir(upper, 0755))
	require.NoError(t, os.Mkdir(work, 0755))
	require.NoError(t, os.Mkdir(filepath.Join(lower, "z-dir"), 0755))
	left := []mount.Mount{{Type: "bind", Source: lower, Options: []string{"bind", "ro"}}}
	right := []mount.Mount{{Type: "overlay", Source: "overlay", Options: []string{
		"lowerdir=" + lower, "upperdir=" + upper, "workdir=" + work,
		"metacopy=off", "redirect_dir=off", "index=off",
	}}}

	// The ordered upperdir walk archives a-file before encountering the
	// unsupported ownership change on z-dir, both created through overlayfs.
	require.NoError(t, mount.WithTempMount(ctx, right, func(merged string) error {
		require.NoError(t, os.WriteFile(filepath.Join(merged, "a-file"), bytes.Repeat([]byte("partial output\n"), 4096), 0644))
		require.NoError(t, os.Chown(filepath.Join(merged, "z-dir"), os.Getuid()+1, os.Getgid()))
		return nil
	}))

	store, err := contentlocal.NewLabeledStore(t.TempDir(), retryLabelStore{})
	require.NoError(t, err)
	const ref = "explicit-overlay-retry"
	attempted := false
	first := observedRetryDiffer{
		retryDiffer: retryDiffer{Comparer: overlay.NewOverlayDiff(store)},
		afterCompare: func(err error) {
			attempted = true
			require.True(t, errdefs.IsNotImplemented(err), "expected fallback, got %v", err)
			require.Contains(t, err.Error(), "directory ownership \"z-dir\"")
			status, statusErr := store.Status(ctx, ref)
			require.NoError(t, statusErr)
			// More than a gzip header/trailer: actual archive bytes reached
			// the ingest before the unsupported directory was encountered.
			require.Greater(t, status.Offset, int64(100))
		},
	}
	service := &local{differs: []differ{first, retryDiffer{Comparer: walking.NewWalkingDiff(store)}}}
	resp, err := service.Diff(ctx, &diffapi.DiffRequest{
		Left:      mount.ToProto(left),
		Right:     mount.ToProto(right),
		Ref:       ref,
		MediaType: ocispec.MediaTypeImageLayerGzip,
	})
	require.NoError(t, err)
	require.True(t, attempted)
	got := oci.DescriptorFromProto(resp.Diff)

	// Compare against an independent, clean walking ingest.
	clean, err := contentlocal.NewLabeledStore(t.TempDir(), retryLabelStore{})
	require.NoError(t, err)
	want, err := walking.NewWalkingDiff(clean).Compare(ctx, left, right,
		corediff.WithReference(ref), corediff.WithMediaType(ocispec.MediaTypeImageLayerGzip))
	require.NoError(t, err)
	require.Equal(t, want, got)
	blob, err := content.ReadBlob(ctx, store, got)
	require.NoError(t, err)
	expectedBlob, err := content.ReadBlob(ctx, clean, want)
	require.NoError(t, err)
	require.Equal(t, expectedBlob, blob)
	require.Equal(t, got.Digest, digest.FromBytes(blob))
	require.Equal(t, got.Size, int64(len(blob)))

	reader, err := gzip.NewReader(bytes.NewReader(blob))
	require.NoError(t, err)
	plain, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	info, err := store.Info(ctx, got.Digest)
	require.NoError(t, err)
	expectedInfo, err := clean.Info(ctx, want.Digest)
	require.NoError(t, err)
	require.Equal(t, digest.FromBytes(plain).String(), info.Labels[labels.LabelUncompressed])
	require.Equal(t, expectedInfo.Labels[labels.LabelUncompressed], info.Labels[labels.LabelUncompressed])
}
