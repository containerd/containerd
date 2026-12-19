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

package modelpack

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/containerd/errdefs"
	modelspec "github.com/modelpack/model-spec/specs-go/v1"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRawFile(t *testing.T) {
	mtime := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	meta, err := json.Marshal(modelspec.FileMetadata{Mode: 0o4750, Uid: 12345, Gid: 12345, ModTime: mtime})
	require.NoError(t, err)

	// org.cncf.model.filepath takes precedence, special bits are dropped.
	f, err := rawFile(map[string]string{
		modelspec.AnnotationFilepath:     "./weights/model.safetensors",
		ocispec.AnnotationTitle:          "ignored.bin",
		modelspec.AnnotationFileMetadata: string(meta),
	})
	require.NoError(t, err)
	assert.Equal(t, file{name: "weights/model.safetensors", perm: 0o750, modTime: mtime}, f)

	// Fall back to the title, as a non-executable file when no mode is recorded.
	f, err = rawFile(map[string]string{ocispec.AnnotationTitle: "tokenizer.json"})
	require.NoError(t, err)
	assert.Equal(t, file{name: "tokenizer.json", perm: 0o644}, f)

	unsafe := []string{
		"", ".", "./", "weights/", "/etc/passwd", "../escape", "a/../b", "a//b", "a/./b", "././a", "bad\x00name",
	}
	if runtime.GOOS == "windows" {
		unsafe = append(unsafe, "checkpoints/epoch:10.bin")
	}
	for _, p := range unsafe {
		_, err := rawFile(map[string]string{modelspec.AnnotationFilepath: p})
		assert.ErrorIs(t, err, errdefs.ErrInvalidArgument, "path=%q", p)
	}
}

func TestExtractRaw(t *testing.T) {
	ctx := t.Context()
	payload := []byte("safetensors-binary-weights-payload")
	mtime := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	dir := t.TempDir()
	f := file{name: "weights/model.safetensors", perm: 0o640, modTime: mtime}
	require.NoError(t, extractRaw(ctx, dir, f, bytes.NewReader(payload)))
	// A layer applied again replaces the file.
	require.NoError(t, extractRaw(ctx, dir, f, bytes.NewReader(payload)))

	dest := filepath.Join(dir, "weights", "model.safetensors")
	got, err := os.ReadFile(dest)
	require.NoError(t, err)
	assert.Equal(t, payload, got)
	if runtime.GOOS == "windows" {
		return
	}
	info, err := os.Stat(dest)
	require.NoError(t, err)
	assert.Equal(t, mtime.Unix(), info.ModTime().Unix())
	assert.Zero(t, info.Mode().Perm()&^0o640)

	// Links are not followed.
	dir, outside := t.TempDir(), t.TempDir()
	require.NoError(t, os.Symlink(outside, filepath.Join(dir, "weights")))
	require.Error(t, extractRaw(ctx, dir, f, bytes.NewReader(payload)))
	entries, err := os.ReadDir(outside)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func tarLayer(t *testing.T, hdrs ...*tar.Header) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, hdr := range hdrs {
		if hdr.Typeflag == tar.TypeReg {
			hdr.Size = int64(len(hdr.Name))
		}
		require.NoError(t, tw.WriteHeader(hdr))
		if hdr.Typeflag == tar.TypeReg {
			_, err := tw.Write([]byte(hdr.Name))
			require.NoError(t, err)
		}
	}
	require.NoError(t, tw.Close())
	return &buf
}

func TestExtractTar(t *testing.T) {
	ctx := t.Context()

	dir := t.TempDir()
	require.NoError(t, extractTar(ctx, dir, tarLayer(t,
		&tar.Header{Typeflag: tar.TypeDir, Name: "config/", Mode: 0o755},
		&tar.Header{Typeflag: tar.TypeReg, Name: "./config/config.json", Mode: 0o4755},
		&tar.Header{Typeflag: tar.TypeSymlink, Name: "config/link", Linkname: "/etc/passwd"},
		&tar.Header{Typeflag: tar.TypeLink, Name: "config/hard", Linkname: "config/config.json"},
		// Not a whiteout: nothing is removed from the layers below.
		&tar.Header{Typeflag: tar.TypeReg, Name: ".wh.config", Mode: 0o644},
	)))
	got, err := os.ReadFile(filepath.Join(dir, "config", "config.json"))
	require.NoError(t, err)
	assert.Equal(t, "./config/config.json", string(got))
	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(dir, "config", "config.json"))
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o755), info.Mode()&(os.ModePerm|os.ModeSetuid))
	}
	for _, name := range []string{"link", "hard"} {
		_, err := os.Lstat(filepath.Join(dir, "config", name))
		assert.ErrorIs(t, err, os.ErrNotExist, name)
	}
	_, err = os.Stat(filepath.Join(dir, ".wh.config"))
	assert.NoError(t, err)

	for name, hdr := range map[string]*tar.Header{
		"char device":  {Typeflag: tar.TypeChar, Name: "null", Mode: 0o666, Devmajor: 1, Devminor: 3},
		"block device": {Typeflag: tar.TypeBlock, Name: "sda", Mode: 0o660, Devmajor: 8},
		"fifo":         {Typeflag: tar.TypeFifo, Name: "pipe", Mode: 0o644},
		"absolute":     {Typeflag: tar.TypeReg, Name: "/etc/passwd", Mode: 0o644},
		"parent":       {Typeflag: tar.TypeReg, Name: "../escape", Mode: 0o644},
	} {
		t.Run(name, func(t *testing.T) {
			parent := t.TempDir()
			dir := filepath.Join(parent, "root")
			require.NoError(t, os.Mkdir(dir, 0o755))

			err := extractTar(ctx, dir, tarLayer(t, hdr))
			assert.ErrorIs(t, err, errdefs.ErrInvalidArgument)
			for _, d := range []string{dir, parent} {
				entries, err := os.ReadDir(d)
				require.NoError(t, err)
				assert.Len(t, entries, map[string]int{dir: 0, parent: 1}[d], d)
			}
		})
	}
}
