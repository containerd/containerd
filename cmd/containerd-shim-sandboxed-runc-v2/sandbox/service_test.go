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

package sandbox

import (
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	api "github.com/containerd/containerd/api/runtime/sandbox/v1"
	"github.com/containerd/errdefs"
	"github.com/containerd/errdefs/pkg/errgrpc"
	gorunc "github.com/containerd/go-runc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/containerd/containerd/v2/pkg/shutdown"
	"github.com/containerd/containerd/v2/pkg/sys/reaper"
)

// TestNewServiceSetsMonitor checks that the service does not rely on the task
// service to make go-runc wait through the reaper.
func TestNewServiceSetsMonitor(t *testing.T) {
	prev := gorunc.Monitor
	t.Cleanup(func() { gorunc.Monitor = prev })
	gorunc.Monitor = nil
	_, sd := shutdown.WithShutdown(context.Background())
	NewService(sd)
	assert.Same(t, reaper.Default, gorunc.Monitor)
}

func TestServiceWithoutSandbox(t *testing.T) {
	ctx := context.Background()
	_, sd := shutdown.WithShutdown(ctx)
	s := NewService(sd)

	// Every sandbox scoped call is NotFound until a sandbox is created.
	_, err := s.StartSandbox(ctx, &api.StartSandboxRequest{SandboxID: testID})
	assert.True(t, errdefs.IsNotFound(errgrpc.ToNative(err)), "start: %v", err)
	_, err = s.StopSandbox(ctx, &api.StopSandboxRequest{SandboxID: testID})
	assert.True(t, errdefs.IsNotFound(errgrpc.ToNative(err)), "stop: %v", err)
	_, err = s.SandboxStatus(ctx, &api.SandboxStatusRequest{SandboxID: testID})
	assert.True(t, errdefs.IsNotFound(errgrpc.ToNative(err)), "status: %v", err)
	_, err = s.PingSandbox(ctx, &api.PingRequest{SandboxID: testID})
	assert.True(t, errdefs.IsNotFound(errgrpc.ToNative(err)), "ping: %v", err)
	_, err = s.WaitSandbox(ctx, &api.WaitSandboxRequest{SandboxID: testID})
	assert.True(t, errdefs.IsNotFound(errgrpc.ToNative(err)), "wait: %v", err)
	_, err = s.SandboxMetrics(ctx, &api.SandboxMetricsRequest{SandboxID: testID})
	assert.True(t, errdefs.IsNotFound(errgrpc.ToNative(err)), "metrics: %v", err)

	_, err = s.UpdateSandbox(ctx, &api.UpdateSandboxRequest{SandboxID: testID})
	assert.True(t, errdefs.IsNotImplemented(errgrpc.ToNative(err)), "update: %v", err)
	_, err = s.CheckpointSandbox(ctx, &api.CheckpointSandboxRequest{SandboxID: testID})
	assert.True(t, errdefs.IsNotImplemented(errgrpc.ToNative(err)), "checkpoint: %v", err)
	_, err = s.RestoreSandbox(ctx, &api.RestoreSandboxRequest{SandboxID: testID})
	assert.True(t, errdefs.IsNotImplemented(errgrpc.ToNative(err)), "restore: %v", err)

	resp, err := s.Platform(ctx, &api.PlatformRequest{SandboxID: testID})
	require.NoError(t, err)
	assert.Equal(t, "linux", resp.GetPlatform().GetOS())

	// Shutting down, even an unknown sandbox, ends the shim.
	select {
	case <-sd.Done():
		t.Fatal("the shim must not shut down before ShutdownSandbox")
	default:
	}
	_, err = s.ShutdownSandbox(ctx, &api.ShutdownSandboxRequest{SandboxID: testID})
	require.NoError(t, err)
	select {
	case <-sd.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("ShutdownSandbox must end the shim")
	}
}

// TestStopRetriesRelease checks that a sandbox is stopped, and Wait returns,
// even when releasing what it holds fails, and that the next stop retries the
// release.
func TestStopRetriesRelease(t *testing.T) {
	ctx := context.Background()
	bundle := t.TempDir()
	// A file where the pin directory belongs makes Cleanup fail.
	pins := filepath.Join(bundle, pinDir)
	require.NoError(t, os.WriteFile(pins, nil, 0o600))
	inst := &instance{cfg: &Config{ID: testID}, bundle: bundle, done: make(chan struct{})}
	s := &Service{}

	require.Error(t, s.stop(ctx, inst))
	assert.True(t, inst.stopped)
	assert.False(t, inst.released)
	select {
	case <-inst.done:
	default:
		t.Fatal("a stopped sandbox must end Wait even if its release failed")
	}

	require.NoError(t, os.Remove(pins))
	require.NoError(t, s.stop(ctx, inst))
	assert.True(t, inst.released)
	require.NoError(t, s.stop(ctx, inst), "stopping a released sandbox is a no-op")
}

func TestSandboxStatusBeforeStart(t *testing.T) {
	ctx := context.Background()
	_, sd := shutdown.WithShutdown(ctx)
	s := NewService(sd)
	s.sandbox = &instance{cfg: &Config{ID: testID}, done: make(chan struct{})}

	// A created sandbox is not ready until it is started.
	status, err := s.SandboxStatus(ctx, &api.SandboxStatusRequest{SandboxID: testID})
	require.NoError(t, err)
	assert.Equal(t, stateNotReady, status.GetState())
	assert.Nil(t, status.GetExitedAt())

	_, err = s.StartSandbox(ctx, &api.StartSandboxRequest{SandboxID: testID})
	require.NoError(t, err)
	status, err = s.SandboxStatus(ctx, &api.SandboxStatusRequest{SandboxID: testID})
	require.NoError(t, err)
	assert.Equal(t, stateReady, status.GetState())
}

func TestShutdownSandboxOther(t *testing.T) {
	ctx := context.Background()
	_, sd := shutdown.WithShutdown(ctx)
	s := NewService(sd)
	s.sandbox = &instance{cfg: &Config{ID: testID}, done: make(chan struct{})}

	// A shutdown meant for another sandbox must neither stop the hosted one
	// nor end the shim.
	_, err := s.ShutdownSandbox(ctx, &api.ShutdownSandboxRequest{SandboxID: "other"})
	assert.True(t, errdefs.IsNotFound(errgrpc.ToNative(err)), "shutdown: %v", err)
	require.NotNil(t, s.sandbox)
	assert.False(t, s.sandbox.stopped)
	select {
	case <-sd.Done():
		t.Fatal("the shim must not shut down for another sandbox")
	default:
	}
}

// TestStopUninterruptible stops a shared-PID pod that has a process in
// uninterruptible sleep. PID 1 of a PID namespace cannot exit before the other
// processes in the namespace, and SIGKILL does not end the init until the
// blocked process wakes up. Until then StopSandbox returns an error and the
// sandbox stays ready. Once the process wakes up, watchInit stops the sandbox
// and releases the PID namespace.
func TestStopUninterruptible(t *testing.T) {
	ctx, bundle, pins, c := newInit(t)
	_, sd := shutdown.WithShutdown(ctx)
	s := NewService(sd)
	inst := &instance{cfg: &Config{ID: c.id}, bundle: bundle, pins: pins, init: c, done: make(chan struct{})}
	s.sandbox = inst
	_, err := s.StartSandbox(ctx, &api.StartSandboxRequest{SandboxID: c.id})
	require.NoError(t, err)

	pid, wake := blockInNamespace(t, pins.PID)
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		s.watchInit(ctx, inst)
	}()
	t.Cleanup(func() {
		wake()
		_, _ = s.StopSandbox(ctx, &api.StopSandboxRequest{SandboxID: c.id})
		select {
		case <-watched:
		case <-time.After(initStopTimeout):
			t.Error("watchInit did not return")
		}
	})

	// The shim gives up before the caller does.
	stopCtx, cancel := context.WithTimeout(ctx, 2*initStopTimeout)
	defer cancel()
	_, err = s.StopSandbox(stopCtx, &api.StopSandboxRequest{SandboxID: c.id})
	require.ErrorContains(t, err, "did not exit after SIGKILL")
	assert.Eventually(t, func() bool {
		stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		return err == nil && strings.Contains(string(stat), ") D ")
	}, 5*time.Second, 10*time.Millisecond, "SIGKILL leaves the blocked process in uninterruptible sleep")
	assert.False(t, c.reaped(), "the init waits for the blocked process")
	status, err := s.SandboxStatus(ctx, &api.SandboxStatusRequest{SandboxID: c.id})
	require.NoError(t, err)
	assert.Equal(t, stateReady, status.GetState(), "the sandbox is not stopped yet")
	var st unix.Statfs_t
	require.NoError(t, unix.Statfs(pins.PID, &st))
	assert.EqualValues(t, unix.NSFS_MAGIC, st.Type, "the PID namespace is still pinned")

	wake()
	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	exit, err := s.WaitSandbox(waitCtx, &api.WaitSandboxRequest{SandboxID: c.id})
	require.NoError(t, err, "the sandbox stops once the init exits")
	assert.EqualValues(t, 128+int(unix.SIGKILL), exit.GetExitStatus())
	// watchInit releases the sandbox. Check that before StopSandbox, which
	// retries a failed release.
	assert.Eventually(t, func() bool {
		_, err := os.Lstat(pins.PID)
		return os.IsNotExist(err)
	}, 10*time.Second, 10*time.Millisecond, "the PID namespace pin is removed")

	_, err = s.StopSandbox(ctx, &api.StopSandboxRequest{SandboxID: c.id})
	require.NoError(t, err)
	assertNoMountsUnder(t, bundle)
}

// blockInNamespace starts a process in the PID namespace pinned at pin. The
// process accesses a FUSE filesystem and does not get an answer. SIGKILL puts
// it in uninterruptible sleep, because the test has already read its request.
// blockInNamespace returns the pid of the process and a function that wakes it
// up by closing the FUSE connection. The kernel closes the connection if the
// test process dies.
func blockInNamespace(t *testing.T, pin string) (int, func()) {
	t.Helper()
	fd, err := unix.Open("/dev/fuse", unix.O_RDWR|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		t.Skipf("FUSE is not available: %v", err)
	}
	dir := t.TempDir()
	wake := sync.OnceFunc(func() { unix.Close(fd) })
	t.Cleanup(func() {
		wake()
		_ = unix.Unmount(dir, unix.MNT_DETACH)
	})
	require.NoError(t, unix.Mount("blocked", dir, "fuse", unix.MS_NOSUID|unix.MS_NODEV,
		fmt.Sprintf("fd=%d,rootmode=40000,user_id=0,group_id=0", fd)))

	// See struct fuse_in_header, fuse_out_header and fuse_init_out in
	// include/uapi/linux/fuse.h.
	readRequest := func() []byte {
		var n int
		req := make([]byte, 128*1024)
		require.Eventually(t, func() bool {
			n, err = unix.Read(fd, req)
			return err == nil
		}, 10*time.Second, 10*time.Millisecond, "no FUSE request")
		require.GreaterOrEqual(t, n, 40, "a request has a header")
		return req[:n]
	}
	const opInit = 26
	req := readRequest()
	require.EqualValues(t, opInit, binary.NativeEndian.Uint32(req[4:]))
	reply := make([]byte, 16+64)
	binary.NativeEndian.PutUint32(reply, uint32(len(reply)))
	copy(reply[8:16], req[8:16])                    // unique
	binary.NativeEndian.PutUint32(reply[16:], 7)    // major
	binary.NativeEndian.PutUint32(reply[20:], 31)   // minor
	binary.NativeEndian.PutUint32(reply[36:], 4096) // max_write
	_, err = unix.Write(fd, reply)
	require.NoError(t, err)

	// setns(2) with CLONE_NEWPID applies to the children of the calling thread.
	// startReaper reaps the process.
	cmd := exec.Command("stat", filepath.Join(dir, "file"))
	inNamespace(t, pin, unix.CLONE_NEWPID, func() (string, error) { return "", cmd.Start() })
	// Skip the requests of other processes on the host.
	for int(binary.NativeEndian.Uint32(readRequest()[32:])) != cmd.Process.Pid {
	}
	return cmd.Process.Pid, wake
}
