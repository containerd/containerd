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

package process

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/pkg/shim/podoperation"
	"github.com/containerd/containerd/v2/pkg/stdio"
	"github.com/containerd/errdefs"
	runc "github.com/containerd/go-runc"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestCheckpointRestorePreservesFileLocks(t *testing.T) {
	bundle := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bundle, "config.json"), []byte(`{}`), 0o600))
	p := &Init{Bundle: bundle, CriuWorkPath: "/work", NoPivotRoot: true}
	config := &CreateConfig{Checkpoint: "/checkpoint", ParentCheckpoint: "/parent"}
	pidFile := newPidFile(t.TempDir())
	require.NoError(t, p.createCheckpointedState(config, pidFile))
	state, ok := p.initState.(*createdCheckpointState)
	require.True(t, ok)
	require.True(t, state.opts.FileLocks, "restore must retain the locks captured by checkpoint")
	require.Equal(t, config.Checkpoint, state.opts.ImagePath)
	require.Equal(t, config.ParentCheckpoint, state.opts.ParentPath)
	require.Equal(t, p.CriuWorkPath, state.opts.WorkDir)
	require.Equal(t, pidFile.Path(), state.opts.PidFile)
	require.True(t, state.opts.NoPivot)
}

func TestCheckpointRestoreSELinuxOptions(t *testing.T) {
	const (
		processLabel = "system_u:system_r:container_t:s0:c43,c692"
		mountLabel   = "system_u:object_r:container_file_t:s0:c43,c692"
	)
	for _, test := range []struct {
		name string
		spec specs.Spec
		args []string
	}{
		{name: "no process or linux"},
		{name: "empty labels", spec: specs.Spec{Process: &specs.Process{}, Linux: &specs.Linux{}}},
		{
			name: "process only",
			spec: specs.Spec{Process: &specs.Process{SelinuxLabel: processLabel}},
			args: []string{"--lsm-profile=selinux:" + processLabel},
		},
		{
			name: "mount only",
			spec: specs.Spec{Linux: &specs.Linux{MountLabel: mountLabel}},
			args: []string{"--lsm-mount-context=" + mountLabel},
		},
		{
			name: "process and mount",
			spec: specs.Spec{Process: &specs.Process{SelinuxLabel: processLabel}, Linux: &specs.Linux{MountLabel: mountLabel}},
			args: []string{"--lsm-profile=selinux:" + processLabel, "--lsm-mount-context=" + mountLabel},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			parent := filepath.Join(t.TempDir(), "work")
			opts := &runc.RestoreOpts{CheckpointOpts: runc.CheckpointOpts{WorkDir: parent}}
			var labeledPath string
			err := prepareCheckpointRestore(opts, &test.spec, func(path, gotLabel string, shared bool) error {
				labeledPath = path
				require.Equal(t, mountLabel, gotLabel)
				require.False(t, shared)
				info, err := os.Stat(path)
				require.NoError(t, err)
				require.Equal(t, os.FileMode(0o700), info.Mode().Perm())
				return nil
			})
			require.NoError(t, err)
			require.Equal(t, test.args, opts.ExtraArgs)
			if test.spec.Linux == nil || test.spec.Linux.MountLabel == "" {
				require.Empty(t, labeledPath)
				require.Equal(t, parent, opts.WorkDir)
				require.NoDirExists(t, parent)
			} else {
				require.Equal(t, parent, filepath.Dir(labeledPath))
				require.Equal(t, labeledPath, opts.WorkDir)
			}
		})
	}
}

func TestCheckpointRestoreWorkDirectoryIsolation(t *testing.T) {
	parent := t.TempDir()
	sibling := filepath.Join(parent, "restore.log")
	require.NoError(t, os.WriteFile(sibling, []byte("another restore"), 0o600))
	spec := &specs.Spec{Linux: &specs.Linux{MountLabel: "target mount label"}}
	var paths []string
	for range 2 {
		opts := &runc.RestoreOpts{CheckpointOpts: runc.CheckpointOpts{WorkDir: parent}}
		require.NoError(t, prepareCheckpointRestore(opts, spec, func(path, _ string, _ bool) error {
			require.Equal(t, parent, filepath.Dir(path))
			return nil
		}))
		paths = append(paths, opts.WorkDir)
	}
	require.NotEqual(t, paths[0], paths[1])
	data, err := os.ReadFile(sibling)
	require.NoError(t, err)
	require.Equal(t, "another restore", string(data))
}

func TestCheckpointRestorePreparationFailure(t *testing.T) {
	for _, test := range []string{"work parent is file", "missing work ancestor", "relabel fails"} {
		t.Run(test, func(t *testing.T) {
			dir := t.TempDir()
			parent := filepath.Join(dir, "work")
			if test == "work parent is file" {
				require.NoError(t, os.WriteFile(parent, []byte("preserve"), 0o600))
			} else if test == "missing work ancestor" {
				parent = filepath.Join(dir, "missing", "work")
			}
			opts := &runc.RestoreOpts{CheckpointOpts: runc.CheckpointOpts{WorkDir: parent}}
			spec := &specs.Spec{Linux: &specs.Linux{MountLabel: "target mount label"}}
			labelErr := errors.New("relabel failed")
			var labeledPath string
			err := prepareCheckpointRestore(opts, spec, func(path, _ string, _ bool) error {
				labeledPath = path
				return labelErr
			})
			require.Error(t, err)
			require.Equal(t, parent, opts.WorkDir)
			if test == "relabel fails" {
				require.ErrorIs(t, err, labelErr)
				require.NoDirExists(t, labeledPath)
				entries, err := os.ReadDir(parent)
				require.NoError(t, err)
				require.Empty(t, entries)
			} else {
				require.Empty(t, labeledPath)
			}
		})
	}
}

func TestCheckpointRestoreRejectsUnreadableSpec(t *testing.T) {
	for _, contents := range []string{"", "{"} {
		t.Run(contents, func(t *testing.T) {
			bundle := t.TempDir()
			if contents != "" {
				require.NoError(t, os.WriteFile(filepath.Join(bundle, "config.json"), []byte(contents), 0o600))
			}
			p := New("container", nil, stdio.Stdio{})
			p.Bundle = bundle
			p.CriuWorkPath = filepath.Join(bundle, "work")
			state := p.initState
			require.ErrorContains(t, p.createCheckpointedState(&CreateConfig{Checkpoint: "/checkpoint"}, newPidFile(bundle)), "failed to read OCI spec for restore")
			require.Same(t, state, p.initState)
			require.Empty(t, p.restoreWorkPath)
			require.NoDirExists(t, p.CriuWorkPath)
		})
	}
}

func TestCheckpointRestoreDeleteWorkDirectory(t *testing.T) {
	for _, test := range []struct {
		name       string
		attempted  bool
		failDelete bool
	}{
		{name: "before start"},
		{name: "failed restore", attempted: true},
		{name: "failed delete", failDelete: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			p, dir := newPauseTestProcess(t, "running")
			p.Bundle = dir
			p.CriuWorkPath = filepath.Join(dir, "work")
			opts := &runc.RestoreOpts{CheckpointOpts: runc.CheckpointOpts{WorkDir: p.CriuWorkPath}}
			spec := &specs.Spec{Linux: &specs.Linux{MountLabel: "target mount label"}}
			require.NoError(t, prepareCheckpointRestore(opts, spec, func(string, string, bool) error { return nil }))
			p.restoreWorkPath = opts.WorkDir
			p.initState = &createdCheckpointState{p: p, opts: opts}
			if test.attempted {
				script := `#!/bin/sh
case "$1" in
restore)
	shift
	while [ "$#" -gt 0 ]; do
		if [ "$1" = --work-path ]; then
			shift
			printf 'restore diagnostic' > "$1/restore.log"
		fi
		shift
	done
	exit 1
	;;
delete) exit 0 ;;
*) exit 1 ;;
esac
`
				require.NoError(t, os.WriteFile(p.runtime.Command, []byte(script), 0o700))
				require.ErrorContains(t, p.Start(t.Context()), "OCI runtime restore failed")
			}
			if test.failDelete {
				writePauseTestControl(t, dir, "delete-error")
				require.ErrorContains(t, p.Delete(t.Context()), "failed to delete task")
				require.DirExists(t, opts.WorkDir)
				require.IsType(t, &createdCheckpointState{}, p.initState)
				require.NoError(t, os.Remove(filepath.Join(dir, "delete-error")))
			}
			require.NoError(t, p.Delete(t.Context()))
			if test.attempted {
				data, err := os.ReadFile(filepath.Join(opts.WorkDir, "restore.log"))
				require.NoError(t, err)
				require.Equal(t, "restore diagnostic", string(data))
			} else {
				require.NoDirExists(t, opts.WorkDir)
			}
			require.DirExists(t, p.CriuWorkPath)
		})
	}
}

func newCheckpointStartProcess(t *testing.T, blocked bool) (*Init, *os.File, string) {
	t.Helper()
	p, dir := newPauseTestProcess(t, "running")
	p.Bundle = dir
	p.io = &processIO{}
	readyPath := filepath.Join(dir, "restore-ready")
	require.NoError(t, unix.Mkfifo(readyPath, 0600))
	ready, err := os.OpenFile(readyPath, os.O_RDWR|unix.O_NONBLOCK, 0)
	require.NoError(t, err)
	t.Cleanup(func() { ready.Close() })
	require.NoError(t, ready.SetReadDeadline(time.Now().Add(5*time.Second)))
	if blocked {
		require.NoError(t, unix.Mkfifo(filepath.Join(dir, "restore-block"), 0600))
		blocker, err := os.OpenFile(filepath.Join(dir, "restore-block"), os.O_RDWR|unix.O_NONBLOCK, 0)
		require.NoError(t, err)
		t.Cleanup(func() { blocker.Close() })
	}
	script := `#!/bin/sh
case "$1" in
restore)
 shift
 while [ "$#" -gt 0 ]; do
   if [ "$1" = --pid-file ]; then shift; printf '%s' "$$" > "$1"; fi
   shift
 done
 printf x > restore-ready
 if [ -p restore-block ]; then read -r reply < restore-block; fi
 exit 0
 ;;
delete) printf x > deleted; exit 0 ;;
*) exit 1 ;;
esac
`
	require.NoError(t, os.WriteFile(p.runtime.Command, []byte(script), 0700))
	p.initState = &createdCheckpointState{p: p, opts: &runc.RestoreOpts{PidFile: filepath.Join(dir, "pid")}}
	return p, ready, dir
}

func TestDeleteRetainsInterruptedCheckpointStart(t *testing.T) {
	p, ready, dir := newCheckpointStartProcess(t, true)
	ctx, cancel := context.WithCancel(t.Context())
	started := make(chan error, 1)
	startDone := make(chan struct{})
	go func() { started <- p.Start(ctx); close(startDone) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-startDone:
		case <-time.After(5 * time.Second):
			t.Error("restore command did not stop")
		}
	})
	_, err := ready.Read(make([]byte, 1))
	require.NoError(t, err)
	deleted := make(chan error, 1)
	deleteCtx, stop := context.WithTimeout(t.Context(), 3*time.Second)
	defer stop()
	go func() { deleted <- p.Delete(deleteCtx) }()
	select {
	case err := <-deleted:
		require.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
	case <-time.After(5 * time.Second):
		t.Fatal("delete could not reach the in-flight restore")
	}
	require.Error(t, <-started)
	require.IsType(t, &createdCheckpointState{}, p.initState)
	require.NoFileExists(t, filepath.Join(dir, "deleted"))
	require.FileExists(t, p.restorePendingPath())
	require.DirExists(t, p.Rootfs)
	require.ErrorIs(t, p.Delete(t.Context()), errdefs.ErrFailedPrecondition)
}

func TestSuccessfulCheckpointStartOutlivesRequestContext(t *testing.T) {
	p, _, dir := newCheckpointStartProcess(t, false)
	ctx, cancel := context.WithCancel(t.Context())
	require.NoError(t, p.Start(ctx))
	cancel()
	status, err := p.Status(t.Context())
	require.NoError(t, err)
	require.Equal(t, "running", status)
	require.Nil(t, p.checkpointRestore)
	require.NoFileExists(t, p.restorePendingPath())
	require.NoFileExists(t, filepath.Join(dir, "deleted"))
	p.SetExited(0)
	require.NoError(t, p.Delete(t.Context()))
}

func TestCheckpointCommandExited(t *testing.T) {
	for _, tc := range []struct {
		err     error
		settled bool
	}{
		{fmt.Errorf("checkpoint: %w", &runc.ExitError{Status: 1}), true},
		{&runc.ExitError{Status: 127}, true},
		{&runc.ExitError{Status: 0}, false},
		{&runc.ExitError{Status: -1}, false},
		{&runc.ExitError{Status: 128}, false},
		{fmt.Errorf("runc did not terminate successfully: exit status 1: %w", &runc.ExitError{Status: 137}), false},
		{errors.New("exec runc: permission denied"), false},
		{errors.New("runc did not terminate successfully: exit status 137: exit status 1: dump failed"), false},
		{errors.New("runc did not terminate successfully: exit status 01: dump failed"), false},
	} {
		require.Equal(t, tc.settled, checkpointCommandExited("runc", tc.err), "%v", tc.err)
	}
}

func TestPodCheckpointFailedCommandSettlement(t *testing.T) {
	for _, tc := range []struct {
		name, script string
		settled      bool
	}{
		{"completed dump", "exit 1", true},
		{"killed dump", "kill -KILL $$", false},
		{"signal status", "exit 137", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			command := filepath.Join(t.TempDir(), "runc")
			require.NoError(t, os.WriteFile(command, []byte("#!/bin/sh\n"+tc.script+"\n"), 0700))
			p := newInit(t, command)
			g, err := podoperation.NewGate(t.TempDir())
			require.NoError(t, err)
			require.NoError(t, g.Arm())
			ctx := podoperation.With(t.Context(), podoperation.Checkpoint, "capture")
			err = g.Run(ctx, func(ctx context.Context) error {
				return p.checkpoint(ctx, &CheckpointConfig{Path: t.TempDir(), WorkDir: t.TempDir()})
			})
			require.Error(t, err)
			if tc.settled {
				require.NoError(t, g.FenceAndWait(t.Context()))
			} else {
				require.Error(t, g.FenceAndWait(t.Context()))
			}
		})
	}
}

func TestPodRestoreJoinsNativeCommandAfterRequestCancellation(t *testing.T) {
	p, ready, dir := newCheckpointStartProcess(t, true)
	input := filepath.Join(t.TempDir(), "owned-input")
	require.NoError(t, os.Mkdir(input, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(input, "pages.img"), []byte("native restore input"), 0600))
	p.ownedCheckpointInput = input
	ctx, cancel := context.WithCancel(t.Context())
	ctx = podoperation.With(ctx, podoperation.Restore, "restore-operation")
	started := make(chan error, 1)
	done := make(chan struct{})
	go func() { started <- p.Start(ctx); close(done) }()
	release, err := os.OpenFile(filepath.Join(dir, "restore-block"), os.O_WRONLY|unix.O_NONBLOCK, 0)
	require.NoError(t, err)
	released := false
	t.Cleanup(func() {
		cancel()
		if !released {
			_, _ = release.Write([]byte("continue\n"))
		}
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("native command did not finish")
		}
		release.Close()
	})
	_, err = ready.Read(make([]byte, 1))
	require.NoError(t, err)
	data, err := os.ReadFile(p.restorePendingPath())
	require.NoError(t, err)
	var marker struct {
		ContainerID string
		Operation   podoperation.Operation
	}
	require.NoError(t, json.Unmarshal(data, &marker))
	require.Equal(t, p.id, marker.ContainerID)
	require.Equal(t, podoperation.Operation{Kind: podoperation.Restore, ID: "restore-operation"}, marker.Operation)
	cancel()
	bounded, stop := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer stop()
	require.ErrorIs(t, p.Delete(bounded), context.DeadlineExceeded)
	require.FileExists(t, p.restorePendingPath())
	require.DirExists(t, input)
	require.NoFileExists(t, filepath.Join(dir, "deleted"))
	_, err = release.Write([]byte("continue\n"))
	require.NoError(t, err)
	released = true
	require.NoError(t, <-started)
	status, err := p.Status(t.Context())
	require.NoError(t, err)
	require.Equal(t, "running", status)
	require.NoFileExists(t, p.restorePendingPath())
	require.NoDirExists(t, input)
	p.SetExited(0)
	require.NoError(t, p.Delete(t.Context()))
}

func TestPodCheckpointFailureKeepsDumpLogOnOutputFilesystem(t *testing.T) {
	for _, owned := range []bool{false, true} {
		t.Run(fmt.Sprint(owned), func(t *testing.T) {
			p := newInit(t, "false")
			p.Bundle = t.TempDir()
			output := t.TempDir()
			work := filepath.Join(output, "work")
			require.NoError(t, os.Mkdir(work, 0700))
			images := filepath.Join(output, "images")
			require.NoError(t, os.Mkdir(images, 0700))
			require.NoError(t, os.WriteFile(filepath.Join(work, "dump.log"), []byte("checkpoint filesystem full"), 0600))
			ctx := t.Context()
			if owned {
				ctx = podoperation.With(ctx, podoperation.Checkpoint, "capture")
			}
			err := p.checkpoint(ctx, &CheckpointConfig{Path: images, WorkDir: work})
			require.Error(t, err)
			if owned {
				require.NoFileExists(t, filepath.Join(p.Bundle, "criu-dump.log"))
				require.ErrorContains(t, err, filepath.Join(work, "dump.log"))
			} else {
				require.FileExists(t, filepath.Join(p.Bundle, "criu-dump.log"))
			}
		})
	}
}
