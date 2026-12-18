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

package v2

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	bootapi "github.com/containerd/containerd/api/runtime/bootstrap/v1"
	taskapi "github.com/containerd/containerd/api/runtime/task/v3"
	"github.com/containerd/ttrpc"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/containerd/containerd/v2/core/events/exchange"
	"github.com/containerd/containerd/v2/core/runtime"
	"github.com/containerd/containerd/v2/pkg/namespaces"
)

// shimRoleEnv makes the test binary act as a shim process or as a shim's delete action.
const shimRoleEnv = "CONTAINERD_TEST_SHIM_ROLE"

func TestMain(m *testing.M) {
	switch os.Getenv(shimRoleEnv) {
	case "hang":
		time.Sleep(time.Duration(math.MaxInt64))
	case "delete":
		os.Exit(killShimFromBundle())
	}
	os.Exit(m.Run())
}

// killShimFromBundle is a shim's delete action: it kills the process named by
// shim.pid in its working directory and waits until that process has exited.
func killShimFromBundle() int {
	data, err := os.ReadFile("shim.pid")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	pidfd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if err := unix.PidfdSendSignal(pidfd, unix.SIGKILL, nil, 0); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	for {
		_, err := unix.Poll([]unix.PollFd{{Fd: int32(pidfd), Events: unix.POLLIN}}, -1)
		if !errors.Is(err, unix.EINTR) {
			return 0
		}
	}
}

// A shim that serves no task calls, run by a process stopped with SIGSTOP, is
// killed by its delete action before cleanupShimTask returns. Its callers then
// remove the bundle, which holds the shim's PID.
func TestCleanupShimTaskReturnsAfterTheStoppedShimExits(t *testing.T) {
	ctx := namespaces.WithNamespace(context.Background(), "test")
	exe, err := os.Executable()
	require.NoError(t, err)
	t.Setenv(shimRoleEnv, "delete")

	root := t.TempDir()
	bundle, err := NewBundle(ctx, filepath.Join(root, "work"), filepath.Join(root, "state"), "task", nil)
	require.NoError(t, err)

	process := exec.Command(exe)
	process.Env = append(os.Environ(), shimRoleEnv+"=hang")
	require.NoError(t, process.Start())
	t.Cleanup(func() {
		_ = process.Process.Kill()
		_ = process.Wait()
	})
	pidfd, err := unix.PidfdOpen(process.Process.Pid, 0)
	if errors.Is(err, unix.ENOSYS) {
		t.Skip("pidfd_open requires Linux 5.3 or later")
	}
	require.NoError(t, err)
	t.Cleanup(func() { _ = unix.Close(pidfd) })
	require.NoError(t, process.Process.Signal(syscall.SIGSTOP))
	require.NoError(t, os.WriteFile(filepath.Join(bundle.Path, "shim.pid"), []byte(strconv.Itoa(process.Process.Pid)), 0o600))

	// A ttrpc server with no task service answers each call with an error.
	address := fmt.Sprintf("@containerd-shim-cleanup-test-%d-%d", os.Getpid(), time.Now().UnixNano())
	listener, err := net.Listen("unix", address)
	require.NoError(t, err)
	server, err := ttrpc.NewServer()
	require.NoError(t, err)
	go func() { _ = server.Serve(ctx, listener) }()
	t.Cleanup(func() { _ = server.Close() })

	deleteAction := shimBinary(bundle, shimBinaryConfig{runtime: exe})
	dial := func(string, time.Duration) (net.Conn, error) { return net.Dial("unix", address) }
	params := &bootapi.BootstrapResult{Version: CurrentShimVersion, Protocol: "ttrpc", Address: "unix://" + address}
	conn, err := makeConnection(ctx, bundle.ID, params, func() {
		cleanupAfterDeadShim(context.WithoutCancel(ctx), bundle.ID, runtime.NewNSMap[ShimInstance](), exchange.NewExchange(), deleteAction)
	}, dial)
	require.NoError(t, err)
	st, err := newShimTask(&shim{bundle: bundle, client: conn, version: CurrentShimVersion})
	require.NoError(t, err)

	require.Error(t, cleanupShimTask(ctx, st))

	ready, err := unix.Poll([]unix.PollFd{{Fd: int32(pidfd), Events: unix.POLLIN}}, 0)
	require.NoError(t, err)
	require.Equal(t, 1, ready, "the stopped shim process outlived cleanupShimTask")
}

type reconnectTaskService struct {
	taskapi.TTRPCTaskService
}

func (reconnectTaskService) Connect(context.Context, *taskapi.ConnectRequest) (*taskapi.ConnectResponse, error) {
	return &taskapi.ConnectResponse{TaskPid: 42}, nil
}

func (reconnectTaskService) Pids(context.Context, *taskapi.PidsRequest) (*taskapi.PidsResponse, error) {
	return &taskapi.PidsResponse{}, nil
}

func TestLoadedShimResolvesBinaryWhenDisconnected(t *testing.T) {
	t.Run("absolute fallback", func(t *testing.T) {
		testLoadedShimResolvesBinaryWhenDisconnected(t, false)
	})
	t.Run("stale named runtime cache", func(t *testing.T) {
		testLoadedShimResolvesBinaryWhenDisconnected(t, true)
	})
}

func testLoadedShimResolvesBinaryWhenDisconnected(t *testing.T, cachedRuntime bool) {
	ctx := namespaces.WithNamespace(context.Background(), "test")
	root := t.TempDir()
	bundle, err := NewBundle(ctx, filepath.Join(root, "work"), filepath.Join(root, "state"), "task", nil)
	require.NoError(t, err)

	recorded := filepath.Join(root, "recorded-shim")
	require.NoError(t, os.WriteFile(recorded, []byte("#!/bin/sh\nexit 1\n"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(bundle.Path, "shim-binary-path"), []byte(recorded), 0o600))
	fallback := filepath.Join(root, "fallback-shim")
	runtimeName := fallback
	if cachedRuntime {
		runtimeName = "io.containerd.cache-regression.v2"
		fallback = filepath.Join(root, "containerd-shim-cache-regression-v2")
		t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	require.NoError(t, os.WriteFile(fallback, []byte("#!/bin/sh\ntouch ../../fallback-called\n"), 0o700))

	address := fmt.Sprintf("@containerd-shim-resolve-test-%d-%d", os.Getpid(), time.Now().UnixNano())
	listener, err := net.Listen("unix", address)
	require.NoError(t, err)
	server, err := ttrpc.NewServer()
	require.NoError(t, err)
	t.Cleanup(func() { _ = server.Close() })
	taskapi.RegisterTTRPCTaskService(server, reconnectTaskService{})
	go func() { _ = server.Serve(ctx, listener) }()
	params := &bootapi.BootstrapResult{Version: CurrentShimVersion, Protocol: "ttrpc", Address: "unix://" + address}
	require.NoError(t, writeBootstrapParams(filepath.Join(bundle.Path, "bootstrap.json"), params))

	m := &ShimManager{
		containers:   fakeContainerStore{runtime: runtimeName},
		sandboxStore: fakeSandboxStore{runtime: runtimeName},
		shims:        runtime.NewNSMap[ShimInstance](),
		events:       exchange.NewExchange(),
	}
	if cachedRuntime {
		m.runtimePaths.Store(filepath.Base(fallback), recorded)
	}
	require.NoError(t, m.loadShim(ctx, bundle))
	require.NoFileExists(t, filepath.Join(root, "state", "fallback-called"))
	instance, err := m.shims.Get(ctx, bundle.ID)
	require.NoError(t, err)
	t.Cleanup(func() { _ = instance.Close() })

	require.NoError(t, os.Remove(recorded))
	require.NoError(t, instance.Close())
	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	require.NoError(t, instance.Client().(*ttrpc.Client).UserOnCloseWait(waitCtx))
	require.FileExists(t, filepath.Join(root, "state", "fallback-called"))
}
