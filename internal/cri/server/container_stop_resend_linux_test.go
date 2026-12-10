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
	"context"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// startHelperProcess starts a process that never installs a SIGTERM handler.
func startHelperProcess(t *testing.T) uint32 {
	t.Helper()
	cmd := exec.Command("sleep", "60")
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	pid := cmd.Process.Pid
	// Wait for the exec, the forked child briefly has a different signal
	// mask.
	require.Eventually(t, func() bool {
		comm, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/comm")
		return err == nil && strings.TrimSpace(string(comm)) == "sleep"
	}, 5*time.Second, 5*time.Millisecond)
	return uint32(pid)
}

func TestStartStopSignalResend(t *testing.T) {
	okKill := func(kills *atomic.Int32) func(context.Context) error {
		return func(context.Context) error {
			kills.Add(1)
			return nil
		}
	}

	t.Run("keeps resending and stop does not release", func(t *testing.T) {
		var kills, released atomic.Int32
		stop := startStopSignalResend(context.Background(), startHelperProcess(t), syscall.SIGTERM,
			okKill(&kills), func() { released.Add(1) })
		require.Eventually(t, func() bool { return kills.Load() >= 2 }, 5*time.Second, 20*time.Millisecond)
		stop()
		assert.Zero(t, released.Load())
	})

	t.Run("request context cancelled releases", func(t *testing.T) {
		var kills, released atomic.Int32
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		stop := startStopSignalResend(ctx, startHelperProcess(t), syscall.SIGTERM,
			okKill(&kills), func() { released.Add(1) })
		require.Eventually(t, func() bool { return kills.Load() >= 1 }, 5*time.Second, 20*time.Millisecond)
		cancel()
		stop()
		assert.Equal(t, int32(1), released.Load())
	})

	t.Run("failed resend releases", func(t *testing.T) {
		var kills, released atomic.Int32
		stop := startStopSignalResend(context.Background(), startHelperProcess(t), syscall.SIGTERM,
			func(context.Context) error {
				kills.Add(1)
				return errors.New("ttrpc: closed")
			}, func() { released.Add(1) })
		require.Eventually(t, func() bool { return released.Load() >= 1 }, 5*time.Second, 20*time.Millisecond)
		stop()
		assert.Equal(t, int32(1), released.Load())
		assert.Equal(t, int32(1), kills.Load())
	})

	t.Run("process that already catches the signal is left alone", func(t *testing.T) {
		// The Go runtime installs a handler for SIGTERM.
		var kills, released atomic.Int32
		stop := startStopSignalResend(context.Background(), uint32(os.Getpid()), syscall.SIGTERM,
			okKill(&kills), func() { released.Add(1) })
		time.Sleep(300 * time.Millisecond)
		stop()
		assert.Zero(t, kills.Load())
		assert.Zero(t, released.Load())
	})

	t.Run("unreadable process is left alone", func(t *testing.T) {
		var kills, released atomic.Int32
		stop := startStopSignalResend(context.Background(), 0x7fffffff, syscall.SIGTERM,
			okKill(&kills), func() { released.Add(1) })
		time.Sleep(300 * time.Millisecond)
		stop()
		assert.Zero(t, kills.Load())
		assert.Zero(t, released.Load())
	})
}
