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
	"errors"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/containerd/containerd/v2/integration/images"
)

// TestStopPodSandboxEndsShim checks that the shim exits when the pod stops. The
// status of the pod and the status and stats of its containers must stay
// available, including after a containerd restart.
func TestStopPodSandboxEndsShim(t *testing.T) {
	if runtimeHandlerIsRunsc() {
		t.Skip("runsc uses grouped shims; direct shim socket connection is not supported")
	}

	testImage := images.Get(images.BusyBox)
	EnsureImageExists(t, testImage)

	sb, sbConfig := PodSandboxConfigWithCleanup(t, "sandbox", "stop-ends-shim")
	cn, err := runtimeService.CreateContainer(sb,
		ContainerConfig("exited", testImage, WithCommand("true")), sbConfig)
	require.NoError(t, err)
	require.NoError(t, runtimeService.StartContainer(cn))
	require.NoError(t, Eventually(func() (bool, error) {
		s, err := runtimeService.ContainerStatus(cn)
		return s.GetState() == runtime.ContainerState_CONTAINER_EXITED, err
	}, 100*time.Millisecond, 30*time.Second))

	pid := getShimPid(t, sb)
	require.NoError(t, syscall.Kill(pid, 0), "the shim must run until the pod is stopped")
	before, err := runtimeService.PodSandboxStatus(sb)
	require.NoError(t, err)

	require.NoError(t, runtimeService.StopPodSandbox(sb))
	require.NoError(t, Eventually(func() (bool, error) {
		return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH), nil
	}, 100*time.Millisecond, 10*time.Second), "the shim must exit when the pod is stopped")

	check := func() *runtime.PodSandboxStatus {
		t.Helper()
		status, err := runtimeService.PodSandboxStatus(sb)
		require.NoError(t, err)
		assert.Equal(t, runtime.PodSandboxState_SANDBOX_NOTREADY, status.GetState())

		cs, err := runtimeService.ContainerStatus(cn)
		require.NoError(t, err)
		assert.Equal(t, runtime.ContainerState_CONTAINER_EXITED, cs.GetState())
		assert.Zero(t, cs.GetExitCode())

		stats, err := runtimeService.ListContainerStats(&runtime.ContainerStatsFilter{Id: cn})
		require.NoError(t, err)
		require.Len(t, stats, 1)
		assert.NotNil(t, stats[0].GetWritableLayer())
		return status
	}
	assert.Equal(t, before.GetCreatedAt(), check().GetCreatedAt())

	require.NoError(t, runtimeService.StopPodSandbox(sb), "stopping again must succeed")

	RestartContainerd(t, syscall.SIGTERM)
	assert.Equal(t, before.GetCreatedAt(), check().GetCreatedAt())
}
