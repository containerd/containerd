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
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	task "github.com/containerd/containerd/api/runtime/task/v3"
	"github.com/containerd/errdefs"
	"github.com/containerd/ttrpc"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/containerd/containerd/v2/core/events/exchange"
	"github.com/containerd/containerd/v2/core/runtime"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/pkg/protobuf/proto"
	"github.com/containerd/containerd/v2/pkg/timeout"
)

// The test binary stands in for a shim and for its delete action, picked by
// shimRoleEnv: "serve" and "serve-delete".
const (
	testShimSocketEnv   = "CONTAINERD_TEST_SHIM_SOCKET"
	testShimShutdownEnv = "CONTAINERD_TEST_SHIM_SHUTDOWN"
	testShimKillEnv     = "CONTAINERD_TEST_SHIM_KILL"
	testShimAfterEnv    = "CONTAINERD_TEST_SHIM_AFTER_KILL"
	testShimLogEnv      = "CONTAINERD_TEST_SHIM_LOG"
	testShimCleanupEnv  = "CONTAINERD_TEST_SHIM_CLEANUP_DELAY"

	// testDeleteRanFile is created in the bundle by every delete action.
	testDeleteRanFile = "delete-ran"
	// testShimEndedFile is created in the bundle by a delete action that
	// signalled the shim.
	testShimEndedFile = "shim-ended"
	// testShimTermDelay is how long the shim takes to exit on SIGTERM.
	testShimTermDelay = 700 * time.Millisecond
	testExitStatus    = 137
)

// testShimTask deletes tasks and handles Shutdown as testShimShutdownEnv says:
// "hang" never answers, "error" fails at once.
type testShimTask struct {
	task.TTRPCTaskService
	shutdown string
}

func (t *testShimTask) Delete(context.Context, *task.DeleteRequest) (*task.DeleteResponse, error) {
	return &task.DeleteResponse{Pid: 1, ExitStatus: testExitStatus}, nil
}

func (t *testShimTask) Shutdown(ctx context.Context, _ *task.ShutdownRequest) (*emptypb.Empty, error) {
	if t.shutdown == "error" {
		return nil, errdefs.ErrFailedPrecondition
	}
	<-ctx.Done()
	select {} // a stuck shim ignores the cancellation too
}

func serveTestShim() int {
	srv, err := ttrpc.NewServer()
	if err != nil {
		return 1
	}
	task.RegisterTTRPCTaskService(srv, &testShimTask{shutdown: os.Getenv(testShimShutdownEnv)})
	l, err := net.Listen("unix", os.Getenv(testShimSocketEnv))
	if err != nil {
		return 1
	}
	if err := os.WriteFile("shim.pid", []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		return 1
	}
	terminate := make(chan os.Signal, 1)
	signal.Notify(terminate, syscall.SIGTERM)
	go func() {
		<-terminate
		time.Sleep(testShimTermDelay)
		os.Exit(1)
	}()
	_ = srv.Serve(context.Background(), l)
	return 1
}

// runTestShimDelete is a delete action. With testShimKillEnv set it kills the
// shim named in the bundle's shim.pid, as a shim's own delete action may;
// without, it leaves the shim running, as containerd-shim-runc-v2's does.
//
// After a kill, testShimAfterEnv "fail" fails the action, and "teardown" keeps
// working in the bundle for a while, logging to testShimLogEnv whether the
// bundle was still there. "term" sends SIGTERM rather than SIGKILL, and the
// shim exits testShimTermDelay later.
//
// A delete action that runs after one signalled the shim, as the disconnect
// cleanup's does, only works in the bundle for testShimCleanupEnv, then
// appends "cleanup done" to the testShimLogEnv log, or "cleanup failed" if the
// bundle was gone by then.
func runTestShimDelete() int {
	if err := os.WriteFile(testDeleteRanFile, nil, 0o600); err != nil {
		return 1
	}
	if os.Getenv(testShimKillEnv) != "" {
		if _, err := os.Stat(testShimEndedFile); err == nil {
			if d, err := time.ParseDuration(os.Getenv(testShimCleanupEnv)); err == nil {
				time.Sleep(d)
				result := "cleanup done"
				if err := os.WriteFile("cleanup", nil, 0o600); err != nil {
					result = "cleanup failed: " + err.Error()
				}
				if code := appendTestShimLog(result); code != 0 {
					return code
				}
			}
		} else if code := endTestShim(); code != 0 {
			return code
		}
	}
	out, err := proto.Marshal(&task.DeleteResponse{Pid: 1, ExitStatus: testExitStatus})
	if err != nil {
		return 1
	}
	_, _ = os.Stdout.Write(out)
	return 0
}

func appendTestShimLog(line string) int {
	f, err := os.OpenFile(os.Getenv(testShimLogEnv), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return 1
	}
	defer f.Close()
	if _, err := f.WriteString(line + "\n"); err != nil {
		return 1
	}
	return 0
}

func endTestShim() int {
	data, err := os.ReadFile("shim.pid")
	if err != nil {
		return 1
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		return 1
	}
	after := os.Getenv(testShimAfterEnv)
	sig := syscall.SIGKILL
	if after == "term" {
		sig = syscall.SIGTERM
	}
	if err := syscall.Kill(pid, sig); err != nil {
		return 1
	}
	if err := os.WriteFile(testShimEndedFile, nil, 0o600); err != nil {
		return 1
	}
	switch after {
	case "fail":
		return 1
	case "teardown":
		time.Sleep(300 * time.Millisecond)
		result := "teardown ok"
		if err := os.WriteFile("teardown", nil, 0o600); err != nil {
			result = "teardown failed: " + err.Error()
		}
		if err := os.WriteFile(os.Getenv(testShimLogEnv), []byte(result), 0o600); err != nil {
			return 1
		}
	}
	return 0
}

type testShim struct {
	task      *shimTask
	bundle    string
	process   *os.Process
	exited    chan struct{}
	onClose   chan struct{}
	removed   bool
	log       func() string
	deleteRan func() bool
}

// startTestShim starts a shim that deletes its task and handles Shutdown as
// shutdown says, with a delete action that kills it when kill is set. after is
// the delete action's testShimAfterEnv, then its testShimCleanupEnv.
func startTestShim(t *testing.T, shutdown string, kill bool, after ...string) *testShim {
	t.Helper()

	self, err := os.Executable()
	require.NoError(t, err)

	dir := t.TempDir()
	bundlePath := filepath.Join(dir, "bundle")
	require.NoError(t, os.Mkdir(bundlePath, 0o700))
	// Unix socket paths are short; t.TempDir() can be too long for one.
	sockDir, err := os.MkdirTemp("", "shim")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "s")

	cmd := exec.Command(self)
	cmd.Dir = bundlePath
	cmd.Env = append(os.Environ(),
		shimRoleEnv+"=serve",
		testShimSocketEnv+"="+sock,
		testShimShutdownEnv+"="+shutdown,
	)
	require.NoError(t, cmd.Start())
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-exited
	})

	var conn net.Conn
	require.Eventually(t, func() bool {
		conn, err = net.Dial("unix", sock)
		return err == nil
	}, 10*time.Second, 10*time.Millisecond, "shim never listened")

	// A delete action inherits containerd's environment and nothing else.
	t.Setenv(shimRoleEnv, "serve-delete")
	if kill {
		t.Setenv(testShimKillEnv, "1")
	}
	if len(after) > 0 {
		t.Setenv(testShimAfterEnv, after[0])
	}
	if len(after) > 1 {
		t.Setenv(testShimCleanupEnv, after[1])
	}
	logPath := filepath.Join(dir, "delete.log")
	t.Setenv(testShimLogEnv, logPath)

	bundle := &Bundle{ID: "test", Path: bundlePath, Namespace: "test"}
	b := shimBinary(bundle, shimBinaryConfig{runtime: self})

	// As in ShimManager, a disconnect cleans up after the dead shim: it runs
	// the delete action and removes the bundle.
	onClose := make(chan struct{})
	onCloseWithNotify, disconnected := notifyDisconnect(func() {
		ctx := namespaces.WithNamespace(context.Background(), "test")
		cleanupAfterDeadShim(ctx, bundle.ID, runtime.NewNSMap[ShimInstance](), exchange.NewExchange(), b)
		close(onClose)
	})
	client := ttrpc.NewClient(conn, ttrpc.WithOnClose(onCloseWithNotify))
	// Registered after the environment above, so it runs while the delete
	// action still sees it.
	t.Cleanup(func() {
		client.Close()
		_ = client.UserOnCloseWait(context.Background())
	})

	s := &shim{
		bundle:       bundle,
		client:       client,
		address:      "ttrpc+unix://" + sock,
		version:      CurrentShimVersion,
		binary:       b,
		disconnected: disconnected,
	}
	st, err := newShimTask(s)
	require.NoError(t, err)

	return &testShim{
		task:    st,
		bundle:  bundlePath,
		process: cmd.Process,
		exited:  exited,
		onClose: onClose,
		log: func() string {
			data, _ := os.ReadFile(logPath)
			return string(data)
		},
		deleteRan: func() bool {
			_, err := os.Stat(filepath.Join(bundlePath, testDeleteRanFile))
			return err == nil
		},
	}
}

func (s *testShim) delete(ctx context.Context) (*runtime.Exit, error) {
	return s.task.delete(ctx, func(context.Context, string) { s.removed = true })
}

func (s *testShim) running() bool {
	select {
	case <-s.exited:
		return false
	default:
		return true
	}
}

func shortShutdownTimeout(t *testing.T) {
	timeout.Set(shutdownTimeout, 200*time.Millisecond)
	t.Cleanup(func() { timeout.Set(shutdownTimeout, 3*time.Second) })
}

// A shim that deleted its task but never answers Shutdown is ended through its
// delete action, and Delete completes.
func TestDeleteEndsShimThatDoesNotAnswerShutdown(t *testing.T) {
	shortShutdownTimeout(t)
	ctx := namespaces.WithNamespace(t.Context(), "test")
	s := startTestShim(t, "hang", true)

	exit, err := s.delete(ctx)
	require.NoError(t, err)
	require.Equal(t, uint32(testExitStatus), exit.Status)
	require.True(t, s.removed, "task record kept")
	require.NoDirExists(t, s.bundle)
	require.False(t, s.running(), "shim still running")
	select {
	case <-s.onClose:
	default:
		t.Fatal("on-close callback did not run")
	}
}

// A delete action that leaves the shim running, as runc's does, proves
// nothing: the task record, the client and the bundle stay for a retry.
func TestDeleteKeepsShimThatSurvivesDeleteAction(t *testing.T) {
	shortShutdownTimeout(t)
	timeout.Set(cleanupTimeout, 300*time.Millisecond)
	t.Cleanup(func() { timeout.Set(cleanupTimeout, 5*time.Second) })
	ctx := namespaces.WithNamespace(t.Context(), "test")
	s := startTestShim(t, "hang", false)

	_, err := s.delete(ctx)
	require.ErrorContains(t, err, "failed to invoke shutdown")
	require.True(t, s.deleteRan(), "delete action did not run")
	require.False(t, s.removed, "task record dropped")
	require.DirExists(t, s.bundle)
	require.True(t, s.running(), "shim not running")
	select {
	case <-s.onClose:
		t.Fatal("client closed")
	default:
	}
}

// Only a shim that lets the whole shutdown timeout pass is ended. A shim that
// answers with an error, or a caller whose context ends first, keeps the
// retry that a failed shutdown allows.
func TestDeleteDoesNotEndShimThatMayStillAnswer(t *testing.T) {
	for _, tc := range []struct {
		name     string
		shutdown string
		ctx      func(context.Context) (context.Context, context.CancelFunc)
	}{
		{
			name:     "shutdown error",
			shutdown: "error",
			ctx:      func(ctx context.Context) (context.Context, context.CancelFunc) { return ctx, func() {} },
		},
		{
			name:     "caller deadline",
			shutdown: "hang",
			ctx: func(ctx context.Context) (context.Context, context.CancelFunc) {
				return context.WithTimeout(ctx, 100*time.Millisecond)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			timeout.Set(shutdownTimeout, time.Second)
			t.Cleanup(func() { timeout.Set(shutdownTimeout, 3*time.Second) })
			s := startTestShim(t, tc.shutdown, true)
			ctx, cancel := tc.ctx(namespaces.WithNamespace(t.Context(), "test"))
			defer cancel()

			_, err := s.delete(ctx)
			require.ErrorContains(t, err, "failed to invoke shutdown")
			require.False(t, s.deleteRan(), "delete action ran")
			require.False(t, s.removed, "task record dropped")
			require.True(t, s.running(), "shim not running")
		})
	}
}

// A delete action that ends the shim can still be working in the bundle when
// the disconnect cleanup runs its own delete action and removes the bundle.
// The cleanup must wait for it.
func TestDeleteActionFinishesBeforeDisconnectCleanup(t *testing.T) {
	shortShutdownTimeout(t)
	ctx := namespaces.WithNamespace(t.Context(), "test")
	s := startTestShim(t, "hang", true, "teardown")

	_, err := s.delete(ctx)
	require.NoError(t, err)
	require.Equal(t, "teardown ok", s.log())
	require.NoDirExists(t, s.bundle)
}

// A delete action that ends the shim and then fails has still ended it. The
// disconnect cleanup drops the task record, so Delete must complete with the
// cached exit rather than leave nothing for a retry to find.
func TestDeleteCompletesWhenDeleteActionFailsAfterEndingShim(t *testing.T) {
	shortShutdownTimeout(t)
	ctx := namespaces.WithNamespace(t.Context(), "test")
	s := startTestShim(t, "hang", true, "fail")

	exit, err := s.delete(ctx)
	require.NoError(t, err)
	require.Equal(t, uint32(testExitStatus), exit.Status)
	require.True(t, s.removed, "task record kept")
	require.False(t, s.running(), "shim still running")
}

// A shim that disconnects only near the end of the wait, after its delete
// action returned, is gone even though the disconnect cleanup is still
// running. Delete completes with the cached exit rather than fail and leave a
// retry nothing to find once the cleanup drops the task record.
func TestDeleteCompletesWhenShimDisconnectsLateWithSlowCleanup(t *testing.T) {
	shortShutdownTimeout(t)
	// The shim disconnects testShimTermDelay (700ms) into the 1s wait, and
	// its cleanup takes another 600ms, past the end of that wait.
	timeout.Set(cleanupTimeout, time.Second)
	t.Cleanup(func() { timeout.Set(cleanupTimeout, 5*time.Second) })
	ctx := namespaces.WithNamespace(t.Context(), "test")
	s := startTestShim(t, "hang", true, "term", "600ms")

	exit, err := s.delete(ctx)
	require.NoError(t, err)
	require.Equal(t, uint32(testExitStatus), exit.Status)
	require.True(t, s.removed, "task record kept")
	require.NoDirExists(t, s.bundle)
}

// The disconnect cleanup waits for a delete action still ending the shim
// before it runs its own, and that wait must not use up its own action's
// cleanup timeout, or that action is killed before it finishes.
func TestDisconnectCleanupGetsFullTimeoutAfterWaiting(t *testing.T) {
	shortShutdownTimeout(t)
	// The ending action works for 300ms after the kill; the cleanup's own
	// action needs 350ms of a 500ms timeout.
	timeout.Set(cleanupTimeout, 500*time.Millisecond)
	t.Cleanup(func() { timeout.Set(cleanupTimeout, 5*time.Second) })
	ctx := namespaces.WithNamespace(t.Context(), "test")
	s := startTestShim(t, "hang", true, "teardown", "350ms")

	_, err := s.delete(ctx)
	require.NoError(t, err)
	require.Equal(t, "teardown okcleanup done\n", s.log())
}

// Delete holds off other delete actions until it has removed the bundle, so
// none runs in a bundle that is being removed. One that was waiting finds the
// bundle gone and does not run.
func TestDeleteActionDoesNotRunWhileBundleIsRemoved(t *testing.T) {
	ctx := namespaces.WithNamespace(t.Context(), "test")
	self, err := os.Executable()
	require.NoError(t, err)
	dir := t.TempDir()
	bundlePath := filepath.Join(dir, "bundle")
	require.NoError(t, os.Mkdir(bundlePath, 0o700))
	logPath := filepath.Join(dir, "delete.log")
	t.Setenv(testShimLogEnv, logPath)
	// As for the disconnect cleanup's delete action, an earlier one ended
	// the shim, so this one only works in the bundle for a while.
	require.NoError(t, os.WriteFile(filepath.Join(bundlePath, testShimEndedFile), nil, 0o600))
	t.Setenv(shimRoleEnv, "serve-delete")
	t.Setenv(testShimKillEnv, "1")
	t.Setenv(testShimCleanupEnv, "300ms")
	b := shimBinary(&Bundle{ID: "test", Path: bundlePath, Namespace: "test"}, shimBinaryConfig{runtime: self})

	deleted := make(chan error, 1)
	go func() {
		_, err := b.Delete(ctx)
		deleted <- err
	}()
	// Delete's action is running, so runDelete waits for it.
	require.Eventually(t, func() bool {
		_, err := os.Stat(filepath.Join(bundlePath, testDeleteRanFile))
		return err == nil
	}, 10*time.Second, 10*time.Millisecond, "delete action never ran")

	_, err = b.runDelete(ctx)
	require.ErrorIs(t, err, errdefs.ErrNotFound)
	require.NoError(t, <-deleted)
	require.NoDirExists(t, bundlePath)
	data, err := os.ReadFile(logPath)
	require.NoError(t, err)
	require.Equal(t, "cleanup done\n", string(data), "a second delete action ran")
}

// A caller whose context ends while the shim is being ended still gets a
// completed Delete, and the bundle is not removed while the disconnect
// cleanup's delete action is still working in it.
func TestDeleteWaitsForDisconnectCleanupAfterCallerDeadline(t *testing.T) {
	shortShutdownTimeout(t)
	timeout.Set(cleanupTimeout, 2*time.Second)
	t.Cleanup(func() { timeout.Set(cleanupTimeout, 5*time.Second) })
	// The caller's 500ms outlasts the 200ms shutdown timeout, so the shim is
	// ended, but not the 700ms the shim takes to exit. Its disconnect cleanup
	// then works in the bundle for another 600ms.
	ctx, cancel := context.WithTimeout(namespaces.WithNamespace(t.Context(), "test"), 500*time.Millisecond)
	defer cancel()
	s := startTestShim(t, "hang", true, "term", "600ms")

	exit, err := s.delete(ctx)
	require.NoError(t, err)
	require.Equal(t, uint32(testExitStatus), exit.Status)
	require.True(t, s.removed, "task record kept")
	<-s.onClose
	require.Equal(t, "cleanup done\n", s.log())
	require.NoDirExists(t, s.bundle)
}
