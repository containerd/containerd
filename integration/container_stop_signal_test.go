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

package integration

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	goruntime "runtime"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/integration/images"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func TestContainerStopSignals(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("Skipped on Windows.")
	}
	if runtimeHandlerIsRunsc() || runtimeHandlerIsKata() {
		t.Skip("this runtime does not support host network")
	}

	testCases := []struct {
		name           string
		stopSignal     runtime.Signal
		expectedSignal runtime.Signal
		trapSignal     string
	}{
		{
			name:           "SIGUSR1 stop signal",
			stopSignal:     runtime.Signal_SIGNAL_SIGUSR1,
			expectedSignal: runtime.Signal_SIGNAL_SIGUSR1,
			trapSignal:     "USR1",
		},
		{
			name:           "SIGUSR2 stop signal",
			stopSignal:     runtime.Signal_SIGNAL_SIGUSR2,
			expectedSignal: runtime.Signal_SIGNAL_SIGUSR2,
			trapSignal:     "USR2",
		},
		{
			name:           "SIGHUP stop signal",
			stopSignal:     runtime.Signal_SIGNAL_SIGHUP,
			expectedSignal: runtime.Signal_SIGNAL_SIGHUP,
			trapSignal:     "HUP",
		},
		{
			name:           "SIGINT stop signal",
			stopSignal:     runtime.Signal_SIGNAL_SIGINT,
			expectedSignal: runtime.Signal_SIGNAL_SIGINT,
			trapSignal:     "INT",
		},
		{
			name:           "SIGTERM stop signal (default)",
			stopSignal:     runtime.Signal_SIGNAL_SIGTERM,
			expectedSignal: runtime.Signal_SIGNAL_SIGTERM,
			trapSignal:     "TERM",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			testPodLogDir := t.TempDir()

			t.Log("Create a pod sandbox")
			sb, sbConfig := PodSandboxConfigWithCleanup(t, "sandbox", "custom-stop-signal-"+tc.name, WithHostNetwork, WithPodLogDirectory(testPodLogDir))

			var (
				testImage     = images.Get(images.BusyBox)
				containerName = "test-container"
			)

			EnsureImageExists(t, testImage)

			t.Log("Create a container with custom stop signal")
			scriptDir := writeStopSignalScript(t)
			cnConfig := ContainerConfig(
				containerName,
				testImage,
				WithCommand("sh", "/stop-signal/stop-signal.sh", tc.trapSignal),
				WithVolumeMount(scriptDir, "/stop-signal"),
				WithLogPath(containerName),
				WithStopSignal(tc.stopSignal),
			)
			cn, err := runtimeService.CreateContainer(sb, cnConfig, sbConfig)
			require.NoError(t, err)
			defer func() {
				assert.NoError(t, runtimeService.RemoveContainer(cn))
			}()

			require.NoError(t, runtimeService.StartContainer(cn))

			status, err := runtimeService.ContainerStatus(cn)
			require.NoError(t, err)
			assert.Equal(t, tc.expectedSignal, status.GetStopSignal(), "Container status should return the configured stop signal")
			assert.Equal(t, runtime.ContainerState_CONTAINER_RUNNING, status.GetState())

			require.NoError(t, runtimeService.StopContainer(cn, 10))

			status, err = runtimeService.ContainerStatus(cn)
			require.NoError(t, err)
			require.Equal(t, runtime.ContainerState_CONTAINER_EXITED, status.GetState())
			assert.Equal(t, int32(0), status.GetExitCode(), "container should exit from the configured stop signal trap")

			t.Log("Check container log")
			content, err := os.ReadFile(filepath.Join(testPodLogDir, containerName))
			require.NoError(t, err)
			checkContainerLog(t, string(content), []string{
				fmt.Sprintf("%s %s Received %s", runtime.Stdout, runtime.LogTagFull, tc.trapSignal),
			})
		})
	}
}

// TestStopContainerDuringHandlerSetup exercises two successive CRI clients. The
// first client loses its deadline while PID 1 has its default signal disposition.
// The second client asks for a graceful stop after PID 1 has installed a handler.
func TestStopContainerDuringHandlerSetup(t *testing.T) {
	if goruntime.GOOS != "linux" || runtimeHandlerIsRunsc() {
		t.Skip("requires a Linux PID namespace with the native runtime")
	}
	sb, sbConfig := PodSandboxConfigWithCleanup(t, "sandbox", "stop-during-handler-setup", WithHostNetwork)
	image := images.Get(images.BusyBox)
	EnsureImageExists(t, image)
	dir := t.TempDir()
	// Keep the disposition of USR1 at its default until the test releases the gate.
	const script = `
		set -eu
		test "$$" = 1
		touch /gate/started
		while test ! -f /gate/arm; do sleep 0.05; done
		trap 'exit 42' USR1
		touch /gate/ready
		while :; do sleep 0.05; done
	`
	cfg := ContainerConfig("delayed-handler", image, WithCommand("sh", "-c", script),
		WithVolumeMount(dir, "/gate"), WithStopSignal(runtime.Signal_SIGNAL_SIGUSR1))
	cn, err := runtimeService.CreateContainer(sb, cfg, sbConfig)
	require.NoError(t, err)
	t.Cleanup(func() {
		assert.NoError(t, runtimeService.StopContainer(cn, 0))
		assert.NoError(t, runtimeService.RemoveContainer(cn))
	})
	require.NoError(t, runtimeService.StartContainer(cn))
	waitForGate := func(name string) {
		t.Helper()
		require.Eventually(t, func() bool {
			_, err := os.Stat(filepath.Join(dir, name))
			return err == nil
		}, 10*time.Second, 20*time.Millisecond)
	}
	waitForGate("started")
	client, conn, err := RawRuntimeClient()
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, err = client.StopContainer(ctx, &runtime.StopContainerRequest{ContainerId: cn, Timeout: 30})
	require.Equal(t, codes.DeadlineExceeded, status.Code(err))

	require.NoError(t, os.WriteFile(filepath.Join(dir, "arm"), nil, 0644))
	waitForGate("ready")
	require.NoError(t, runtimeService.StopContainer(cn, 3))
	result, err := runtimeService.ContainerStatus(cn)
	require.NoError(t, err)
	require.Equal(t, int32(42), result.GetExitCode(), "the installed stop handler should run")
}

func TestDefaultContainerStopSignal(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("Skipped on Windows.")
	}
	if runtimeHandlerIsRunsc() || runtimeHandlerIsKata() {
		t.Skip("this runtime does not support host network")
	}

	t.Logf("Create a pod config")
	sb, sbConfig := PodSandboxConfigWithCleanup(t, "sandbox", "default-stop-signal", WithHostNetwork)

	var (
		testImage     = images.Get(images.BusyBox)
		containerName = "test-container"
	)

	EnsureImageExists(t, testImage)

	t.Log("Create a container without custom stop signal")
	cnConfig := ContainerConfig(
		containerName,
		testImage,
		WithCommand("sh", "-c", "sleep 1000"),
	)
	cn, err := runtimeService.CreateContainer(sb, cnConfig, sbConfig)
	require.NoError(t, err)
	defer func() {
		assert.NoError(t, runtimeService.RemoveContainer(cn))
	}()

	require.NoError(t, runtimeService.StartContainer(cn))

	status, err := runtimeService.ContainerStatus(cn)
	require.NoError(t, err)

	assert.Equal(t, runtime.Signal_SIGNAL_SIGTERM, status.GetStopSignal())

	require.NoError(t, runtimeService.StopContainer(cn, 10))

	status, err = runtimeService.ContainerStatus(cn)
	require.NoError(t, err)
	assert.Equal(t, runtime.ContainerState_CONTAINER_EXITED, status.GetState())
}

func writeStopSignalScript(t *testing.T) string {
	t.Helper()

	scriptDir := t.TempDir()
	scriptPath := filepath.Join(scriptDir, "stop-signal.sh")
	script := `#!/bin/sh
set -eu

signal="$1"
child=""

cleanup() {
	echo "Received ${signal}"
	if [ -n "${child}" ]; then
		kill "${child}" 2>/dev/null || true
	fi
	exit 0
}

trap cleanup "${signal}"

sleep 5000 &
child="$!"
wait "${child}"
`
	require.NoError(t, os.WriteFile(scriptPath, []byte(script), 0644))
	return scriptDir
}
