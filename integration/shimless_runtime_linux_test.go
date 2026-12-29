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

package integration

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/containerd/containerd/v2/integration/images"
)

const (
	// shimlessRuntimeHandler is the CRI runtime handler of the OF shimless runtime.
	shimlessRuntimeHandler = "shimless"
	// runcRuntimeHandler is the default runc runtime handler, used as the control group.
	runcRuntimeHandler = "runc"
	// containerRunningTimeout is the timeout waiting for a container to reach the RUNNING state.
	containerRunningTimeout = 30 * time.Second
	// containerRunningPollInterval is the poll interval of the container state checks.
	containerRunningPollInterval = time.Second
	// ppidLineFields is the field count of a well formed PPid line in /proc/<pid>/status.
	ppidLineFields = 2
	// ancestryMaxHops bounds the process ancestry walk up to PID 1.
	ancestryMaxHops = 64
)

// OF: shimless runtime feature. Containers created with the "shimless"
// runtime handler are managed by the in-daemon task service
// (io.containerd.shimless.v2 plugin) instead of a per-container shim
// process. The test verifies the full CRI lifecycle and the absence of any
// containerd-shim process in the container process ancestry, with a runc
// container as the control group.
func TestShimlessRuntimeLifecycle(t *testing.T) {
	t.Logf("Create a sandbox with the shimless runtime handler")
	sbConfig := PodSandboxConfig("sandbox", "default", WithHostNetwork)
	sb, err := runtimeService.RunPodSandbox(sbConfig, shimlessRuntimeHandler)
	require.NoError(t, err)
	t.Cleanup(func() {
		assert.NoError(t, runtimeService.StopPodSandbox(sb))
		assert.NoError(t, runtimeService.RemovePodSandbox(sb))
	})

	pauseImage := images.Get(images.Pause)
	EnsureImageExists(t, pauseImage)

	t.Logf("Create and start a container with the shimless runtime handler")
	cnConfig := ContainerConfig("shimless-container", pauseImage)
	cn, err := runtimeService.CreateContainer(sb, cnConfig, sbConfig)
	require.NoError(t, err)
	t.Cleanup(func() {
		assert.NoError(t, runtimeService.StopContainer(cn, containerStopTimeout))
		assert.NoError(t, runtimeService.RemoveContainer(cn))
	})
	require.NoError(t, runtimeService.StartContainer(cn))

	require.Eventually(t, func() bool {
		status, err := runtimeService.ContainerStatus(cn)
		return err == nil && status.GetState() == v1.ContainerState_CONTAINER_RUNNING
	}, containerRunningTimeout, containerRunningPollInterval, "shimless container should be running")

	t.Logf("Verify the container processes have no containerd-shim ancestor")
	pids := ofPidsInContainerCgroup(t, cn)
	require.NotEmpty(t, pids, "no process found in the container cgroup")
	for _, pid := range pids {
		has, comm, err := ofHasShimAncestor(pid)
		require.NoError(t, err, "failed to inspect ancestry of pid %d", pid)
		require.False(t, has, "pid %d must not have a shim ancestor, found %q", pid, comm)
	}
	// The shimless manager reparents the container init process, so its
	// direct parent is PID 1 (no intermediate supervisor).
	initPid := pids[0]
	ppid, err := ofProcPPid(initPid)
	require.NoError(t, err)
	assert.Equal(t, 1, ppid, "shimless container init process should be reparented to PID 1, got parent %d", ppid)

	t.Logf("Control group: a runc container must have a containerd-shim ancestor")
	sbConfigRunc := PodSandboxConfig("sandbox", "default", WithHostNetwork)
	sbRunc, err := runtimeService.RunPodSandbox(sbConfigRunc, runcRuntimeHandler)
	require.NoError(t, err)
	t.Cleanup(func() {
		assert.NoError(t, runtimeService.StopPodSandbox(sbRunc))
		assert.NoError(t, runtimeService.RemovePodSandbox(sbRunc))
	})
	cnRunc, err := runtimeService.CreateContainer(sbRunc, ContainerConfig("runc-control-container", pauseImage), sbConfigRunc)
	require.NoError(t, err)
	t.Cleanup(func() {
		assert.NoError(t, runtimeService.StopContainer(cnRunc, containerStopTimeout))
		assert.NoError(t, runtimeService.RemoveContainer(cnRunc))
	})
	require.NoError(t, runtimeService.StartContainer(cnRunc))
	require.Eventually(t, func() bool {
		status, err := runtimeService.ContainerStatus(cnRunc)
		return err == nil && status.GetState() == v1.ContainerState_CONTAINER_RUNNING
	}, containerRunningTimeout, containerRunningPollInterval, "runc control container should be running")

	runcPids := ofPidsInContainerCgroup(t, cnRunc)
	require.NotEmpty(t, runcPids)
	has, comm, err := ofHasShimAncestor(runcPids[0])
	require.NoError(t, err)
	require.True(t, has, "runc container is expected to have a containerd-shim ancestor, but none found (closest comm %q)", comm)

	t.Logf("Stop and remove the shimless container")
	require.NoError(t, runtimeService.StopContainer(cn, containerStopTimeout))
	require.NoError(t, runtimeService.RemoveContainer(cn))
	_, err = runtimeService.ContainerStatus(cn)
	require.Error(t, err, "container status should fail after removal")
}

// ofPidsInContainerCgroup returns the pids of the processes whose
// cgroup path contains the container id. It works for both cgroup v1 and v2
// and does not depend on CRI status reporting (the shimless runtime does not
// populate ContainerStatus.pid today).
func ofPidsInContainerCgroup(t *testing.T, containerID string) []int {
	t.Helper()
	entries, err := os.ReadDir("/proc")
	require.NoError(t, err)
	var pids []int
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		data, err := os.ReadFile(filepath.Join("/proc", e.Name(), "cgroup"))
		if err != nil {
			continue
		}
		if strings.Contains(string(data), containerID) {
			pids = append(pids, pid)
		}
	}
	sort.Ints(pids)
	return pids
}

// ofHasShimAncestor walks the process ancestry of pid up to PID 1 and reports
// whether any ancestor is a containerd shim process, returning its comm.
func ofHasShimAncestor(pid int) (bool, string, error) {
	cur := pid
	for i := 0; i < ancestryMaxHops; i++ {
		comm, err := ofProcComm(cur)
		if err != nil {
			return false, "", err
		}
		if strings.Contains(comm, "containerd-shim") {
			return true, comm, nil
		}
		ppid, err := ofProcPPid(cur)
		if err != nil {
			return false, "", err
		}
		if ppid <= 1 {
			return false, "", nil
		}
		cur = ppid
	}
	return false, "", nil
}

func ofProcComm(pid int) (string, error) {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "comm"))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

func ofProcPPid(pid int) (int, error) {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "status"))
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "PPid:") {
			fields := strings.Fields(line)
			if len(fields) != ppidLineFields {
				return 0, fmt.Errorf("malformed PPid line %q for pid %d", line, pid)
			}
			return strconv.Atoi(fields[1])
		}
	}
	return 0, fmt.Errorf("no PPid line found for pid %d", pid)
}
