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

package erofsutils_test

import (
	"archive/tar"
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/containerd/containerd/v2/internal/erofsutils"
)

// TestFsckExtractOwnership checks that FsckExtract preserves the ownership of
// the files, and fails when it cannot, instead of extracting them as the
// current user as fsck.erofs does.
func TestFsckExtractOwnership(t *testing.T) {
	for _, tool := range []string{"mkfs.erofs", "fsck.erofs"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(err)
		}
	}
	const uid, gid = 1000, 1001

	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	require.NoError(t, tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "file", Mode: 0o644, Uid: uid, Gid: gid}))
	require.NoError(t, tw.Close())
	tmp := t.TempDir()
	image := filepath.Join(tmp, "layer.erofs")
	cmd := exec.Command("mkfs.erofs", "--quiet", "-zlz4", "--tar=f", image)
	cmd.Stdin = &b
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))

	probe := filepath.Join(tmp, "probe")
	require.NoError(t, os.WriteFile(probe, nil, 0o644))
	canChown := os.Lchown(probe, uid, gid) == nil

	dir := filepath.Join(tmp, "rootfs")
	err = erofsutils.FsckExtract(context.Background(), image, dir)
	if !canChown {
		assert.ErrorContains(t, err, "failed to preserve the attributes")
		return
	}
	require.NoError(t, err)
	fi, err := os.Lstat(filepath.Join(dir, "file"))
	require.NoError(t, err)
	st := fi.Sys().(*syscall.Stat_t)
	assert.Equal(t, uint32(uid), st.Uid)
	assert.Equal(t, uint32(gid), st.Gid)
}

// TestFsckExtractIgnoredXattr checks that FsckExtract fails when fsck.erofs,
// running as a non-root user, ignores an xattr that it cannot set.
func TestFsckExtractIgnoredXattr(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("fsck.erofs only ignores xattrs as a non-root user")
	}
	for _, tool := range []string{"mkfs.erofs", "fsck.erofs"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(err)
		}
	}

	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	require.NoError(t, tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "file", Mode: 0o644,
		Uid: os.Getuid(), Gid: os.Getgid(), Format: tar.FormatPAX,
		PAXRecords: map[string]string{"SCHILY.xattr.trusted.foo": "bar"}}))
	require.NoError(t, tw.Close())
	tmp := t.TempDir()
	image := filepath.Join(tmp, "layer.erofs")
	cmd := exec.Command("mkfs.erofs", "--quiet", "-zlz4", "--tar=f", image)
	cmd.Stdin = &b
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))

	err = erofsutils.FsckExtract(context.Background(), image, filepath.Join(tmp, "rootfs"))
	assert.ErrorContains(t, err, "ignored xattr")
}
