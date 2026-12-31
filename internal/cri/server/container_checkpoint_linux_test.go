//go:build linux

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

package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/containers"
	criconfig "github.com/containerd/containerd/v2/internal/cri/config"
	"github.com/containerd/containerd/v2/internal/cri/store/container"
	"github.com/containerd/containerd/v2/internal/cri/store/image"
	"github.com/containerd/containerd/v2/pkg/cio"
	"github.com/containerd/containerd/v2/plugins"
	"github.com/stretchr/testify/require"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/containerd/containerd/api/types/runc/options"
)

type checkpointPreflightContainer struct {
	*fakeSpecOnlyContainer
	runtime string
	taskErr error
}

func (c *checkpointPreflightContainer) Info(context.Context, ...client.InfoOpts) (containers.Container, error) {
	return containers.Container{Runtime: containers.RuntimeInfo{Name: c.runtime}}, nil
}

func (c *checkpointPreflightContainer) Task(context.Context, cio.Attach) (client.Task, error) {
	return nil, c.taskErr
}

func TestCheckpointContainerRuntimePreflight(t *testing.T) {
	for _, test := range []struct {
		runtime string
		invalid bool
		criu    bool
	}{
		{runtime: "io.containerd.kata.v2"},
		{runtime: "io.containerd.kata-qemu.v2"},
		{runtime: "io.containerd.kata-fc.v2"},
		{runtime: plugins.RuntimeRuncV2, criu: true},
		{runtime: "io.containerd.unknown.v2", criu: true},
		{runtime: "kata-fc", criu: true},
		{runtime: "custom.io.containerd.kata.v2", criu: true},
		{runtime: "io.containerd.kata.v2", invalid: true},
	} {
		t.Run(test.runtime+fmt.Sprint(test.invalid), func(t *testing.T) {
			rt := test.runtime
			bin := t.TempDir()
			probe := filepath.Join(bin, "criu-called")
			const probeScript = `#!/bin/sh
printf called > "$CRIU_TEST_PROBE"
exit 1
`
			require.NoError(t, os.WriteFile(filepath.Join(bin, "criu"), []byte(probeScript), checkpointDirPerm))
			t.Setenv("PATH", bin)
			t.Setenv("CRIU_TEST_PROBE", probe)

			c := newTestCRIService()
			metadata, base, status, testImage, _ := getContainerStatusTestData(t)
			status.StartedAt = time.Now().UnixNano()
			taskErr := errors.New("checkpoint task boundary reached")
			ctnr := &checkpointPreflightContainer{fakeSpecOnlyContainer: base.(*fakeSpecOnlyContainer), runtime: rt, taskErr: taskErr}
			stored, err := container.NewContainer(*metadata, container.WithFakeStatus(*status), container.WithContainer(ctnr))
			require.NoError(t, err)
			require.NoError(t, c.containerStore.Add(stored))
			images, err := image.NewFakeStore([]image.Image{*testImage})
			require.NoError(t, err)
			c.ImageService = &fakeImageService{imageStore: images}

			location := filepath.Join(t.TempDir(), "checkpoint-output")
			if test.invalid {
				location += ";index=bad;pageServer=1234"
			}
			response, err := c.CheckpointContainer(context.Background(), &runtime.CheckpointContainerRequest{ContainerId: stored.ID, Location: location})
			require.Nil(t, response)
			if test.invalid {
				require.ErrorContains(t, err, "invalid checkpoint location")
				require.NotErrorIs(t, err, taskErr, "invalid location must not reach the task boundary")
			} else if !test.criu {
				require.ErrorIs(t, err, taskErr)
				if _, statErr := os.Stat(probe); !os.IsNotExist(statErr) {
					t.Fatalf("VM checkpoint must not invoke CRIU: stat error = %v", statErr)
				}
			} else {
				require.ErrorContains(t, err, "CRIU binary not found or too old")
				require.FileExists(t, probe)
			}
		})
	}
}

func TestParseCheckpointLocation(t *testing.T) {
	for _, test := range []struct {
		name    string
		suffix  string
		index   int
		page    string
		wantErr bool
	}{
		{name: "plain directory", index: 1},
		{name: "extended location", suffix: ";index=2;pageServer=1234", index: 2, page: "1234"},
		{name: "invalid index", suffix: ";index=bad;pageServer=1234", wantErr: true},
		{name: "zero index", suffix: ";index=0;pageServer=1234", wantErr: true},
		{name: "negative index", suffix: ";index=-1;pageServer=1234", wantErr: true},
		{name: "extra parameter", suffix: ";index=1;pageServer=1234;extra=1", wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "checkpoint-output")
			target, index, image, page, err := ParseLocation(path + test.suffix)
			if test.wantErr {
				require.Error(t, err)
				if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
					t.Fatalf("invalid location must not create directories: stat error = %v", statErr)
				}
				return
			}
			require.NoError(t, err)
			require.Equal(t, path, target)
			require.Equal(t, test.index, index)
			require.Equal(t, test.page, page)
			if test.suffix == "" {
				require.Empty(t, image, "plain checkpoint uses the task service temporary image directory")
			} else {
				require.Equal(t, filepath.Join(path, "checkpoint", "2"), image)
			}
		})
	}
}

func TestCheckpointOptsKataPaths(t *testing.T) {
	for _, rt := range []string{"io.containerd.kata.v2", "io.containerd.kata-qemu.v2", "io.containerd.kata-fc.v2"} {
		t.Run(rt, func(t *testing.T) {
			info := &client.CheckpointTaskInfo{}
			err := withCheckpointOpts(rt, "/work", "/images", "", criuStateFirstCheck)(info)
			require.NoError(t, err)
			opts, ok := info.Options.(*options.CheckpointOptions)
			require.True(t, ok, "Kata checkpoint accepts the shared checkpoint path options")
			require.Equal(t, "/work", opts.WorkPath)
			require.Equal(t, "/images", opts.ImagePath)
			require.False(t, opts.Exit, "VM checkpoint must leave the source running")
			require.Equal(t, "FIRST_CKPT", info.CritState)
		})
	}
}

// TestCheckpointImportDirUsesRootDir pins the scratch directory a checkpoint
// payload is unpacked into to the persistent root, never the volatile state
// directory. VM rootfs diffs are sparse block images whose apparent size is the
// whole disk and tar extraction fills the holes, so unpacking into the small
// tmpfs under StateDir fails with ENOSPC.
func TestCheckpointImportDirUsesRootDir(t *testing.T) {
	rootDir := filepath.Join(t.TempDir(), "root")
	stateDir := filepath.Join(t.TempDir(), "state")
	require.NoError(t, os.MkdirAll(rootDir, 0755))
	require.NoError(t, os.MkdirAll(stateDir, 0755))

	c := &criService{config: criconfig.Config{RootDir: rootDir, StateDir: stateDir}}

	dir, err := c.newCheckpointImportDir()
	require.NoError(t, err)
	defer os.RemoveAll(dir)

	require.True(t, strings.HasPrefix(filepath.Dir(dir), rootDir),
		"checkpoint import dir %q must live under RootDir %q", dir, rootDir)
	require.NotEqual(t, stateDir, filepath.Dir(dir),
		"checkpoint import dir must not land under StateDir")
	require.Contains(t, filepath.Base(dir), "cri-checkpoint-import-")
}

// TestCopyCheckpointPayloadSparse verifies that copying a VM checkpoint payload
// preserves holes in the exported rootfs diff instead of materialising the full
// logical size, while still copying the small metadata files and directory tree.
func TestCopyCheckpointPayloadSparse(t *testing.T) {
	src := t.TempDir()
	dst := t.TempDir()

	// A sparse rootfs diff: 8MiB logical, data only at head and tail.
	const logical = 8 << 20
	head := bytes.Repeat([]byte{0xAB}, 4096)
	tail := bytes.Repeat([]byte{0xCD}, 4096)
	var buf bytes.Buffer
	buf.Write(head)
	buf.Write(make([]byte, logical-2*4096))
	buf.Write(tail)
	require.NoError(t, os.WriteFile(filepath.Join(src, "rootfs-diff.drive_0"), buf.Bytes(), 0644))

	// A small metadata file and a subdirectory to ensure tree copy works.
	require.NoError(t, os.WriteFile(filepath.Join(src, "memory"), []byte("small-memory"), 0600))
	require.NoError(t, os.MkdirAll(filepath.Join(src, "sub"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(src, "sub", "x"), []byte("y"), 0644))

	require.NoError(t, copyCheckpointPayload(dst, src, true))

	// Content correctness.
	got := filepath.Join(dst, "rootfs-diff.drive_0")
	fi, err := os.Stat(got)
	require.NoError(t, err)
	require.Equal(t, int64(logical), fi.Size())
	data, err := os.ReadFile(got)
	require.NoError(t, err)
	require.Equal(t, head, data[:4096])
	require.Equal(t, tail, data[logical-4096:])

	// Small files preserved.
	m, err := os.ReadFile(filepath.Join(dst, "memory"))
	require.NoError(t, err)
	require.Equal(t, "small-memory", string(m))
	x, err := os.ReadFile(filepath.Join(dst, "sub", "x"))
	require.NoError(t, err)
	require.Equal(t, "y", string(x))

	// Sparseness on disk.
	var st syscall.Stat_t
	require.NoError(t, syscall.Stat(got, &st))
	require.Less(t, st.Blocks*512, int64(logical/2),
		"rootfs diff not sparse: allocated=%d logical=%d", st.Blocks*512, logical)
}
