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

package apply

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/containerd/continuity/sysx"
	"github.com/klauspost/compress/zstd"
	digest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/diff"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/internal/erofsutils"
	"github.com/containerd/containerd/v2/pkg/testutil"
	"github.com/containerd/containerd/v2/plugins/content/local"
	"github.com/containerd/containerd/v2/plugins/snapshots/overlay/overlayutils"
)

// TestApplyErofs applies native EROFS layers onto a directory holding the
// files of a lower layer, uncompressed and compressed with zstd.
func TestApplyErofs(t *testing.T) {
	testutil.RequiresRoot(t)

	ctx := context.Background()
	tmp := t.TempDir()
	cs, err := local.NewStore(filepath.Join(tmp, "content"))
	require.NoError(t, err)
	// As the overlay snapshotter does.
	userxattr, err := overlayutils.NeedsUserXAttr(tmp)
	require.NoError(t, err)

	type layerImage struct {
		name  string
		image []byte
	}
	var layers []layerImage

	image := filepath.Join(tmp, "go-erofs.erofs")
	require.NoError(t, erofsutils.ConvertTarErofs(ctx, bytes.NewReader(erofsTestTar(t)), image, ""))
	b, err := os.ReadFile(image)
	require.NoError(t, err)
	layers = append(layers, layerImage{"go-erofs", b})

	for _, l := range layers {
		var compressed bytes.Buffer
		zw, err := zstd.NewWriter(&compressed)
		require.NoError(t, err)
		_, err = zw.Write(l.image)
		require.NoError(t, err)
		require.NoError(t, zw.Close())

		for _, blob := range []struct {
			name   string
			desc   ocispec.Descriptor
			data   []byte
			diffID digest.Digest
		}{
			{"raw", ocispec.Descriptor{MediaType: images.MediaTypeErofsLayer,
				Digest: digest.FromBytes(l.image), Size: int64(len(l.image))}, l.image, digest.FromBytes(l.image)},
			{"zstd", ocispec.Descriptor{MediaType: images.MediaTypeErofsLayer + "+zstd",
				Digest: digest.FromBytes(compressed.Bytes()), Size: int64(compressed.Len())}, compressed.Bytes(), digest.FromBytes(l.image)},
			// The diff ID is the digest of the blob, as the EROFS differ
			// returns, and the size is the one of the blob, even if the
			// descriptor does not tell it.
			{"sha512-nosize", ocispec.Descriptor{MediaType: images.MediaTypeErofsLayer,
				Digest: digest.SHA512.FromBytes(l.image)}, l.image, digest.SHA512.FromBytes(l.image)},
		} {
			desc := blob.desc
			require.NoError(t, content.WriteBlob(ctx, cs, desc.Digest.String(), bytes.NewReader(blob.data),
				ocispec.Descriptor{Digest: desc.Digest, Size: int64(len(blob.data))}))

			for _, mountType := range []string{"bind", "overlay"} {
				t.Run(l.name+"/"+blob.name+"/"+mountType, func(t *testing.T) {
					lower := t.TempDir()
					require.NoError(t, os.MkdirAll(filepath.Join(lower, "etc"), 0o755))
					require.NoError(t, os.WriteFile(filepath.Join(lower, "etc", "removed"), []byte("removed"), 0o644))
					require.NoError(t, os.WriteFile(filepath.Join(lower, "etc", "kept"), []byte("kept"), 0o644))
					require.NoError(t, os.MkdirAll(filepath.Join(lower, "opaque"), 0o755))
					require.NoError(t, os.WriteFile(filepath.Join(lower, "opaque", "old"), []byte("old"), 0o644))

					var mounts []mount.Mount
					if mountType == "bind" {
						mounts = []mount.Mount{{Type: "bind", Source: lower, Options: []string{"rbind", "rw"}}}
					} else {
						upper, work := t.TempDir(), t.TempDir()
						options := []string{"lowerdir=" + lower, "upperdir=" + upper, "workdir=" + work}
						if userxattr {
							options = append(options, "userxattr")
						}
						mounts = []mount.Mount{{Type: "overlay", Source: "overlay", Options: options}}
					}
					var progress []int64
					d, err := NewFileSystemApplier(cs).Apply(ctx, desc, mounts, diff.WithProgress(func(_ ocispec.Descriptor, p int64) {
						progress = append(progress, p)
					}))
					require.NoError(t, err)
					assert.Equal(t, ocispec.Descriptor{
						MediaType: images.MediaTypeErofsLayer,
						Digest:    blob.diffID,
						Size:      int64(len(l.image)),
					}, d)
					assert.Equal(t, int64(len(blob.data)), progress[len(progress)-1])

					require.NoError(t, mount.WithReadonlyTempMount(ctx, mounts, func(root string) error {
						p := filepath.Join(root, "etc", "hostname")
						b, err := os.ReadFile(p)
						require.NoError(t, err)
						assert.Equal(t, "hello\n", string(b))
						fi, err := os.Lstat(p)
						require.NoError(t, err)
						assert.Equal(t, os.FileMode(0o644)|os.ModeSetuid, fi.Mode())
						v, err := sysx.LGetxattr(p, "user.foo")
						require.NoError(t, err)
						assert.Equal(t, "bar", string(v))
						fi2, err := os.Lstat(filepath.Join(root, "etc", "hostname.link"))
						require.NoError(t, err)
						assert.True(t, os.SameFile(fi, fi2), "hard link")
						target, err := os.Readlink(filepath.Join(root, "etc", "localtime"))
						require.NoError(t, err)
						assert.Equal(t, "/usr/share/zoneinfo/UTC", target)

						assert.FileExists(t, filepath.Join(root, "etc", "kept"))
						assert.NoFileExists(t, filepath.Join(root, "etc", "removed"))
						assert.NoFileExists(t, filepath.Join(root, "etc", ".wh.removed"))
						assert.FileExists(t, filepath.Join(root, "opaque", "new"))
						assert.NoFileExists(t, filepath.Join(root, "opaque", ".wh..wh..opq"))
						assert.NoFileExists(t, filepath.Join(root, "opaque", "old"))
						return nil
					}))
				})
			}
		}
	}
}

// erofsTestTar returns the OCI layer tar the EROFS test layers are made from.
func erofsTestTar(t *testing.T) []byte {
	type entry struct {
		hdr  tar.Header
		data string
	}
	entries := []entry{
		{tar.Header{Typeflag: tar.TypeDir, Name: "etc/", Mode: 0o755}, ""},
		{tar.Header{Typeflag: tar.TypeReg, Name: "etc/hostname", Mode: 0o4644,
			PAXRecords: map[string]string{"SCHILY.xattr.user.foo": "bar"}}, "hello\n"},
		{tar.Header{Typeflag: tar.TypeLink, Name: "etc/hostname.link", Linkname: "etc/hostname"}, ""},
		{tar.Header{Typeflag: tar.TypeSymlink, Name: "etc/localtime", Linkname: "/usr/share/zoneinfo/UTC", Mode: 0o777}, ""},
		{tar.Header{Typeflag: tar.TypeReg, Name: "etc/.wh.removed", Mode: 0o600}, ""},
		{tar.Header{Typeflag: tar.TypeDir, Name: "opaque/", Mode: 0o755}, ""},
		{tar.Header{Typeflag: tar.TypeReg, Name: "opaque/.wh..wh..opq", Mode: 0o600}, ""},
		{tar.Header{Typeflag: tar.TypeReg, Name: "opaque/new", Mode: 0o644}, "new"},
	}

	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	for _, e := range entries {
		e.hdr.Size = int64(len(e.data))
		e.hdr.Format = tar.FormatPAX
		require.NoError(t, tw.WriteHeader(&e.hdr))
		_, err := io.WriteString(tw, e.data)
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	return b.Bytes()
}

// TestDecompressErofsCancel checks that decompressing a +zstd layer stops
// once the context is cancelled.
func TestDecompressErofsCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cs, err := local.NewStore(t.TempDir())
	require.NoError(t, err)

	var compressed bytes.Buffer
	zw, err := zstd.NewWriter(&compressed)
	require.NoError(t, err)
	_, err = zw.Write(make([]byte, 1<<20))
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	desc := ocispec.Descriptor{
		MediaType: images.MediaTypeErofsLayer + "+zstd",
		Digest:    digest.FromBytes(compressed.Bytes()),
		Size:      int64(compressed.Len()),
	}
	require.NoError(t, content.WriteBlob(ctx, cs, desc.Digest.String(), bytes.NewReader(compressed.Bytes()), desc))
	ra, err := cs.ReaderAt(ctx, desc)
	require.NoError(t, err)
	defer ra.Close()

	cancel()
	var out bytes.Buffer
	_, err = decompressErofs(ctx, ra, desc, diff.ApplyConfig{}, &out)
	require.ErrorIs(t, err, context.Canceled)
	assert.Zero(t, out.Len())
}

// TestApplyErofsProgressFailure checks that a layer that fails to apply is
// not reported as fully extracted.
func TestApplyErofsProgressFailure(t *testing.T) {
	ctx := context.Background()
	cs, err := local.NewStore(t.TempDir())
	require.NoError(t, err)
	data := bytes.Repeat([]byte{0xff}, 4096)
	desc := ocispec.Descriptor{MediaType: images.MediaTypeErofsLayer, Digest: digest.FromBytes(data), Size: int64(len(data))}
	require.NoError(t, content.WriteBlob(ctx, cs, desc.Digest.String(), bytes.NewReader(data), desc))

	var progress []int64
	_, err = NewFileSystemApplier(cs).Apply(ctx, desc, []mount.Mount{{Type: "bind", Source: t.TempDir(), Options: []string{"rbind", "rw"}}},
		diff.WithProgress(func(_ ocispec.Descriptor, p int64) { progress = append(progress, p) }))
	require.Error(t, err)
	assert.NotContains(t, progress, desc.Size)
}
