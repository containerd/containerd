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

package erofs

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/containerd/errdefs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/internal/dmverity"
)

func TestErofsfuseArgs(t *testing.T) {
	for _, tc := range []struct {
		name    string
		options []string
		want    []string
		wantErr bool
	}{
		{
			name:    "kernel-only options are dropped",
			options: []string{"ro", "loop"},
			want:    []string{"-o", "ro,allow_other,default_permissions", "/layer.erofs", "/mp"},
		},
		{
			name:    "data devices",
			options: []string{"ro", "loop", "device=/a.blob", "device=/b.blob"},
			want:    []string{"-o", "ro,allow_other,default_permissions", "--device=/a.blob", "--device=/b.blob", "/layer.erofs", "/mp"},
		},
		{
			name:    "dm-verity is refused",
			options: []string{"ro", "loop", dmverity.MountOption + "/layer.erofs.dmverity"},
			wantErr: true,
		},
		{
			name:    "dm-verity of a data device is refused",
			options: []string{"ro", "device=/a.blob", dmverity.DeviceMountOption + "0=/a.blob.dmverity"},
			wantErr: true,
		},
		{
			name:    "unknown options are refused",
			options: []string{"ro", "dax"},
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args, err := erofsfuseArgs(mount.Mount{Type: "erofs", Source: "/layer.erofs", Options: tc.options}, "/mp")
			if tc.wantErr {
				require.Error(t, err)
				assert.True(t, errdefs.IsFailedPrecondition(err), "unexpected error type: %v", err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, args)
		})
	}
}

func TestCheckFUSEMountInfo(t *testing.T) {
	for _, tc := range []struct {
		name    string
		info    mount.Info
		wantErr bool
	}{
		{
			name: "erofsfuse",
			info: mount.Info{Mountpoint: "/mp", FSType: "fuse.erofsfuse"},
		},
		{
			name: "fuse without subtype",
			info: mount.Info{Mountpoint: "/mp", FSType: "fuse"},
		},
		{
			name:    "nothing mounted",
			info:    mount.Info{Mountpoint: "/", FSType: "ext4"},
			wantErr: true,
		},
		{
			name:    "FUSE mounted on a parent",
			info:    mount.Info{Mountpoint: "/", FSType: "fuse.erofsfuse"},
			wantErr: true,
		},
		{
			name:    "not FUSE",
			info:    mount.Info{Mountpoint: "/mp", FSType: "fuseblk-not"},
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkFUSEMountInfo(tc.info, "/mp")
			if tc.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// TestMountFUSENotMounted checks that an erofsfuse that exits successfully
// without mounting, as it does when the FUSE session fails to mount, fails the
// mount instead of leaving an empty directory in place of the layer.
func TestMountFUSENotMounted(t *testing.T) {
	bin := t.TempDir()
	script := "#!/bin/sh\necho 'fuse: mount failed: Operation not permitted' >&2\nexit 0\n"
	require.NoError(t, os.WriteFile(filepath.Join(bin, erofsfuseBinary), []byte(script), 0755))
	t.Setenv("PATH", bin)

	mp := filepath.Join(t.TempDir(), "mp")
	_, err := mountFUSE(context.Background(), mount.Mount{Type: "erofs", Source: "/layer.erofs", Options: []string{"ro"}}, mp)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Operation not permitted", "the output of erofsfuse should be reported")
}

// TestMountFUSECanceled checks that a stalled erofsfuse start is stopped when
// the request is canceled.
func TestMountFUSECanceled(t *testing.T) {
	bin := t.TempDir()
	script := "#!/bin/sh\nexec sleep 60\n"
	require.NoError(t, os.WriteFile(filepath.Join(bin, erofsfuseBinary), []byte(script), 0755))
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	mp := filepath.Join(t.TempDir(), "mp")
	_, err := mountFUSE(ctx, mount.Mount{Type: "erofs", Source: "/layer.erofs", Options: []string{"ro"}}, mp)
	require.Error(t, err)
	assert.Less(t, time.Since(start), 30*time.Second, "the start must not run until erofsfuse exits")
}
