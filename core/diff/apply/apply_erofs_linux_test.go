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
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/containerd/continuity/sysx"

	"github.com/klauspost/compress/zstd"
	"github.com/moby/sys/userns"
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
)

// TestApplyErofs applies native EROFS layers onto a directory holding the
// files of a lower layer: uncompressed images that go-erofs reads, and
// lz4-compressed ones that are extracted with fsck.erofs. Each of them is
// also applied compressed with zstd.
func TestApplyErofs(t *testing.T) {
	testutil.RequiresRoot(t)

	ctx := context.Background()
	tmp := t.TempDir()
	cs, err := local.NewStore(filepath.Join(tmp, "content"))
	require.NoError(t, err)

	type layerImage struct {
		name   string
		image  []byte
		opaque bool
	}
	var layers []layerImage

	image := filepath.Join(tmp, "go-erofs.erofs")
	require.NoError(t, erofsutils.ConvertTarErofs(ctx, bytes.NewReader(erofsTestTar(t, true)), image, ""))
	b, err := os.ReadFile(image)
	require.NoError(t, err)
	layers = append(layers, layerImage{"go-erofs", b, true})

	if _, err := exec.LookPath("mkfs.erofs"); err != nil {
		t.Logf("skipping lz4 images: %v", err)
	} else if _, err := exec.LookPath("fsck.erofs"); err != nil {
		t.Logf("skipping lz4 images: %v", err)
	} else {
		// fsck.erofs cannot set the trusted.overlay.opaque xattr in a
		// user namespace. It can create the whiteout (0:0 character
		// device) there, which Linux allows since 5.8.
		opaque := !userns.RunningInUserNS()
		image := filepath.Join(tmp, "lz4.erofs")
		cmd := exec.Command("mkfs.erofs", "--quiet", "-zlz4", "--aufs", "--tar=f", image)
		cmd.Stdin = bytes.NewReader(erofsTestTar(t, opaque))
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		b, err := os.ReadFile(image)
		require.NoError(t, err)
		layers = append(layers, layerImage{"lz4", b, opaque})
	}

	for _, l := range layers {
		var compressed bytes.Buffer
		zw, err := zstd.NewWriter(&compressed)
		require.NoError(t, err)
		_, err = zw.Write(l.image)
		require.NoError(t, err)
		require.NoError(t, zw.Close())

		for _, blob := range []struct {
			mediaType string
			data      []byte
		}{
			{images.MediaTypeErofsLayer, l.image},
			{images.MediaTypeErofsLayer + "+zstd", compressed.Bytes()},
		} {
			desc := ocispec.Descriptor{
				MediaType: blob.mediaType,
				Digest:    digest.FromBytes(blob.data),
				Size:      int64(len(blob.data)),
			}
			require.NoError(t, content.WriteBlob(ctx, cs, desc.Digest.String(), bytes.NewReader(blob.data), desc))

			for _, mountType := range []string{"bind", "overlay"} {
				t.Run(l.name+"/"+blob.mediaType+"/"+mountType, func(t *testing.T) {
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
						mounts = []mount.Mount{{Type: "overlay", Source: "overlay", Options: []string{
							"lowerdir=" + lower, "upperdir=" + upper, "workdir=" + work,
						}}}
					}
					d, err := NewFileSystemApplier(cs).Apply(ctx, desc, mounts)
					require.NoError(t, err)
					assert.Equal(t, ocispec.Descriptor{
						MediaType: images.MediaTypeErofsLayer,
						Digest:    digest.FromBytes(l.image),
						Size:      int64(len(l.image)),
					}, d)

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
						if l.opaque {
							assert.NoFileExists(t, filepath.Join(root, "opaque", "old"))
						}
						return nil
					}))
				})
			}
		}
	}
}

// erofsTestTar returns the OCI layer tar the EROFS test layers are made from.
func erofsTestTar(t *testing.T, opaque bool) []byte {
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
	}
	if opaque {
		entries = append(entries, entry{tar.Header{Typeflag: tar.TypeReg, Name: "opaque/.wh..wh..opq", Mode: 0o600}, ""})
	}
	entries = append(entries, entry{tar.Header{Typeflag: tar.TypeReg, Name: "opaque/new", Mode: 0o644}, "new"})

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

// TestFsckErofsFailure checks that fsckErofs returns the error of fsck.erofs
// and removes its temporary directory.
func TestFsckErofsFailure(t *testing.T) {
	if _, err := exec.LookPath("fsck.erofs"); err != nil {
		t.Skip(err)
	}
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)

	image := bytes.Repeat([]byte{0xff}, 8192)
	openErr := errors.New("go-erofs failed")
	_, _, err := fsckErofs(context.Background(), bytes.NewReader(image), int64(len(image)), openErr)
	require.ErrorIs(t, err, openErr)
	require.ErrorContains(t, err, "fsck.erofs failed")

	entries, err := os.ReadDir(tmp)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

// TestApplyErofsWithoutSize applies EROFS layers whose descriptors omit the
// size, which the content store does not need.
func TestApplyErofsWithoutSize(t *testing.T) {
	testutil.RequiresRoot(t)

	ctx := context.Background()
	tmp := t.TempDir()
	cs, err := local.NewStore(filepath.Join(tmp, "content"))
	require.NoError(t, err)

	builders := map[string][]string{"go-erofs": nil}
	if _, err := exec.LookPath("mkfs.erofs"); err != nil {
		t.Logf("skipping lz4 image: %v", err)
	} else if _, err := exec.LookPath("fsck.erofs"); err != nil {
		t.Logf("skipping lz4 image: %v", err)
	} else {
		builders["lz4"] = []string{"mkfs.erofs", "--quiet", "-zlz4", "--aufs", "--tar=f"}
	}
	for name, mkfs := range builders {
		t.Run(name, func(t *testing.T) {
			image := filepath.Join(t.TempDir(), "layer.erofs")
			src := erofsTestTar(t, false)
			if mkfs == nil {
				require.NoError(t, erofsutils.ConvertTarErofs(ctx, bytes.NewReader(src), image, ""))
			} else {
				cmd := exec.Command(mkfs[0], append(mkfs[1:], image)...)
				cmd.Stdin = bytes.NewReader(src)
				out, err := cmd.CombinedOutput()
				require.NoError(t, err, string(out))
			}
			b, err := os.ReadFile(image)
			require.NoError(t, err)
			dgst := digest.FromBytes(b)
			require.NoError(t, content.WriteBlob(ctx, cs, dgst.String(), bytes.NewReader(b),
				ocispec.Descriptor{Digest: dgst, Size: int64(len(b))}))

			root := t.TempDir()
			d, err := NewFileSystemApplier(cs).Apply(ctx,
				ocispec.Descriptor{MediaType: images.MediaTypeErofsLayer, Digest: dgst},
				[]mount.Mount{{Type: "bind", Source: root, Options: []string{"rbind", "rw"}}})
			require.NoError(t, err)
			assert.Equal(t, int64(len(b)), d.Size)
			c, err := os.ReadFile(filepath.Join(root, "etc", "hostname"))
			require.NoError(t, err)
			assert.Equal(t, "hello\n", string(c))
		})
	}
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
