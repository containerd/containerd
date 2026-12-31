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
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/pkg/archive/tartest"
	"github.com/containerd/containerd/v2/pkg/testutil"
)

func TestGetOverlayPath(t *testing.T) {
	good := []string{"upperdir=/test/upper", "lowerdir=/test/lower1:/test/lower2", "workdir=/test/work"}
	path, parents, err := getOverlayPath(good)
	if err != nil {
		t.Fatalf("Get overlay path failed: %v", err)
	}
	if path != "/test/upper" {
		t.Fatalf("Unexpected upperdir: %q", path)
	}
	if len(parents) != 2 || parents[0] != "/test/lower1" || parents[1] != "/test/lower2" {
		t.Fatalf("Unexpected parents: %v", parents)
	}

	bad := []string{"lowerdir=/test/lower"}
	_, _, err = getOverlayPath(bad)
	if err == nil {
		t.Fatalf("An error is expected")
	}
}

// A child user namespace can have the same uid_map as the initial one.
// Direct extraction would try to set trusted.overlay.opaque without the
// required capability in the initial namespace.
func TestApplyOpaqueWhiteoutFullIDMap(t *testing.T) {
	testutil.RequiresRoot(t)
	const (
		child     = "CONTAINERD_TEST_FULL_ID_MAP"
		noOverlay = 77
	)
	if os.Getenv(child) == "" {
		if strconv.IntSize < 64 {
			t.Skip("a full ID mapping requires a 64-bit SysProcIDMap.Size")
		}
		size := uint32(math.MaxUint32)
		ids := []syscall.SysProcIDMap{{Size: int(size)}}
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestApplyOpaqueWhiteoutFullIDMap$", "-test.root")
		cmd.Env = append(os.Environ(), child+"=1", "TMPDIR="+t.TempDir())
		cmd.SysProcAttr = &syscall.SysProcAttr{
			Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWNS,
			UidMappings: ids,
			GidMappings: ids,
		}
		out, err := cmd.CombinedOutput()
		if errors.Is(err, unix.EPERM) || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSPC) {
			t.Skipf("cannot create a user namespace with a full ID mapping: %v", err)
		}
		if cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == noOverlay {
			t.Skipf("overlayfs unavailable in user namespace: %s", out)
		}
		require.NoError(t, err, "%s", out)
		return
	}

	lower := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(lower, "app"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(lower, "app", "old"), nil, 0644))
	mounts := []mount.Mount{{
		Type:    "overlay",
		Source:  "overlay",
		Options: []string{"lowerdir=" + lower, "upperdir=" + t.TempDir(), "workdir=" + t.TempDir(), "userxattr"},
	}}

	// Probe the mount separately so an EPERM from apply always fails the test.
	err := mount.WithTempMount(t.Context(), mounts, func(root string) error {
		_, err := os.Stat(filepath.Join(root, "app", "old"))
		return err
	})
	if errors.Is(err, unix.EPERM) || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENODEV) {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(noOverlay)
	}
	require.NoError(t, err)

	tc := tartest.TarContext{}
	layer := tartest.TarFromWriterTo(tartest.TarAll(
		tc.Dir("app", 0755),
		tc.File("app/.wh..wh..opq", nil, 0644),
		tc.File("app/new", []byte("new"), 0644),
	))
	defer layer.Close()
	require.NoError(t, apply(t.Context(), mounts, layer, false))
	require.NoError(t, mount.WithTempMount(t.Context(), mounts, func(root string) error {
		_, err := os.Stat(filepath.Join(root, "app", "old"))
		require.ErrorIs(t, err, os.ErrNotExist)
		data, err := os.ReadFile(filepath.Join(root, "app", "new"))
		require.NoError(t, err)
		require.Equal(t, "new", string(data))
		return nil
	}))
}
