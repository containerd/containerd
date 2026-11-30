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

package blockfile

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/containerd/containerd/v2/pkg/testutil"
)

func TestRecoverExt4ViewPreservesSparseImage(t *testing.T) {
	testutil.RequiresRoot(t)
	mkfs, err := exec.LookPath("mkfs.ext4")
	if err != nil {
		t.Skipf("Could not find mkfs.ext4: %v", err)
	}

	dir := t.TempDir()
	src := filepath.Join(dir, "sparse")
	dst := filepath.Join(dir, "recovered")
	const size = int64(128 << 20)
	file, err := os.Create(src)
	require.NoError(t, err)
	require.NoError(t, file.Truncate(size))
	require.NoError(t, file.Close())
	out, err := exec.CommandContext(t.Context(), mkfs, "-F", "-q", src).CombinedOutput()
	require.NoError(t, err, "%s", out)
	markExt4NeedsRecovery(t, src)

	file, err = os.Open(src)
	require.NoError(t, err)
	hole, err := file.Seek(0, unix.SEEK_HOLE)
	require.NoError(t, file.Close())
	if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.EOPNOTSUPP) || hole == size {
		t.Skip("Backing filesystem does not report sparse extents")
	}
	require.NoError(t, err)

	recovered, err := recoverExt4View(t.Context(), src, dst)
	require.NoError(t, err)
	require.True(t, recovered)
	var before, after unix.Stat_t
	require.NoError(t, unix.Stat(src, &before))
	require.NoError(t, unix.Stat(dst, &after))
	require.Equal(t, size, after.Size)
	allocated := int64(after.Blocks) * 512
	t.Logf("Image size %d bytes, allocated %d bytes before and %d bytes after recovery", size, int64(before.Blocks)*512, allocated)
	require.Less(t, allocated, size/2)
}

func TestCopyRecoveryDataCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var dst bytes.Buffer
	src := bytes.NewReader(make([]byte, 2*recoveryCopyChunkSize))
	err := copyRecoveryData(ctx, cancelOnWrite{Writer: &dst, cancel: cancel}, src, int64(src.Len()))
	require.ErrorIs(t, err, context.Canceled)
	require.Len(t, dst.Bytes(), recoveryCopyChunkSize)
}

type cancelOnWrite struct {
	io.Writer
	cancel context.CancelFunc
}

func (w cancelOnWrite) Write(p []byte) (int, error) {
	w.cancel()
	return w.Writer.Write(p)
}
