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
	"github.com/containerd/ttrpc"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/containerd/containerd/v2/core/events/exchange"
	"github.com/containerd/containerd/v2/core/runtime"
	"github.com/containerd/containerd/v2/pkg/namespaces"
)

// shimRoleEnv makes the test binary act as a shim process or as a shim's delete action.
const shimRoleEnv = "CONTAINERD_TEST_SHIM_ROLE"

// shimAddressEnv is the address that the start action prints.
const shimAddressEnv = "CONTAINERD_TEST_SHIM_ADDRESS"

func TestMain(m *testing.M) {
	switch os.Getenv(shimRoleEnv) {
	case "hang":
		time.Sleep(time.Duration(math.MaxInt64))
	case "delete":
		os.Exit(killShimFromBundle())
	case "start":
		os.Exit(startSlowly())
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

// startSlowly is a shim's start action that takes a while to print the address,
// after it has left the shim running.
func startSlowly() int {
	if err := os.WriteFile("started", nil, 0o600); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	time.Sleep(500 * time.Millisecond)
	fmt.Printf(`{"version": 3, "protocol": "ttrpc", "address": %q}`, os.Getenv(shimAddressEnv))
	return 0
}

// A caller that gives up while the shim starts does not stop the start action:
// containerd would not learn the address of a shim that is already running.
func TestStartOutlivesItsCaller(t *testing.T) {
	ctx, cancel := context.WithCancel(namespaces.WithNamespace(t.Context(), "test"))
	defer cancel()
	exe, err := os.Executable()
	require.NoError(t, err)

	address := fmt.Sprintf("containerd-shim-start-test-%d-%d", os.Getpid(), time.Now().UnixNano())
	listener, err := net.Listen("unix", "@"+address)
	require.NoError(t, err)
	defer listener.Close()

	dir := t.TempDir()
	go func() {
		for ctx.Err() == nil {
			if _, err := os.Stat(filepath.Join(dir, "started")); err == nil {
				cancel()
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	b := shimBinary(dir, shimBinaryConfig{
		runtime: exe,
		env:     []string{shimRoleEnv + "=start", shimAddressEnv + "=" + address},
	})
	s, err := b.Start(ctx, nil, func() {})
	require.NoError(t, err)
	require.Error(t, ctx.Err())
	s.Close()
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

	deleteAction := shimBinary(bundle.Path, shimBinaryConfig{runtime: exe})
	dial := func(string, time.Duration) (net.Conn, error) { return net.Dial("unix", address) }
	params := &bootapi.BootstrapResult{Version: CurrentShimVersion, Protocol: "ttrpc", Address: "unix://" + address}
	conn, err := makeConnection(ctx, bundle.ID, params, func() {
		cleanupAfterDeadShim(context.WithoutCancel(ctx), bundle.ID, runtime.NewNSMap[ShimInstance](), exchange.NewExchange(), deleteAction)
	}, dial)
	require.NoError(t, err)
	st, err := newShimTask(&shim{id: bundle.ID, namespace: bundle.Namespace, path: bundle.Path, client: conn, version: CurrentShimVersion})
	require.NoError(t, err)

	require.Error(t, cleanupShimTask(ctx, st))

	ready, err := unix.Poll([]unix.PollFd{{Fd: int32(pidfd), Events: unix.POLLIN}}, 0)
	require.NoError(t, err)
	require.Equal(t, 1, ready, "the stopped shim process outlived cleanupShimTask")
}
