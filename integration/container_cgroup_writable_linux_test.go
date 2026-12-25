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
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/containerd/cgroups/v3"
	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/integration/images"
	"github.com/containerd/containerd/v2/integration/internal/daemon"
	"github.com/containerd/containerd/v2/integration/remote"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func newContainerdProcess(t *testing.T, cgroupWritableEnabled bool) *daemon.Daemon {
	return daemon.Run(t, daemon.Config{
		Dir: t.TempDir(),
		ConfigTOML: fmt.Appendf(nil, `
version = 3

[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.runc]
  cgroup_writable = %t
%s
`,
			cgroupWritableEnabled, RuncHandlerConfig("")),
	}, daemon.CRIReady)
}

func TestContainerCgroupWritable(t *testing.T) {
	if cgroups.Mode() != cgroups.Unified {
		t.Skip("requires cgroup v2")
	}

	testCases := []struct {
		name                  string
		cgroupWritableEnabled bool
		mountMode             runtime.CgroupMountMode
		expectWritable        bool
	}{
		{
			name:                  "writable cgroup",
			cgroupWritableEnabled: true,
			expectWritable:        true,
		},
		{
			name:                  "readonly cgroup",
			cgroupWritableEnabled: false,
			expectWritable:        false,
		},
		{
			name:                  "readonly mount mode overrides writable cgroup",
			cgroupWritableEnabled: true,
			mountMode:             runtime.CgroupMountMode_CGROUP_MOUNT_MODE_READ_ONLY,
			expectWritable:        false,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			ctrd := newContainerdProcess(t, testCase.cgroupWritableEnabled)

			// Get the runtime service
			runtimeService, err := remote.NewRuntimeService(ctrd.Address(), 1*time.Minute)
			require.NoError(t, err)

			t.Cleanup(func() {
				cleanupPods(t, runtimeService)
				assert.NoError(t, runtimeService.Close(context.Background()))
			})

			imageName := images.Get(images.BusyBox)
			pullImagesByCRI(t, newCRIImageService(t, ctrd.Address()), imageName)

			// Create a test sandbox
			sbConfig := &runtime.PodSandboxConfig{
				Metadata: &runtime.PodSandboxMetadata{
					Name:      "sandbox",
					Namespace: "cgroup-writable",
				},
			}
			sb, err := runtimeService.RunPodSandbox(sbConfig, "")
			require.NoError(t, err)

			containerName := "cgroup-writable-test"
			cnConfig := &runtime.ContainerConfig{
				Metadata: &runtime.ContainerMetadata{
					Name: containerName,
				},
				Image: &runtime.ImageSpec{
					Image: imageName,
				},
				Command: []string{"sh", "-c", "sleep 1d"},
				Linux: &runtime.LinuxContainerConfig{
					SecurityContext: &runtime.LinuxContainerSecurityContext{
						CgroupMountMode: testCase.mountMode,
					},
				},
			}

			cn, err := runtimeService.CreateContainer(sb, cnConfig, sbConfig)
			require.NoError(t, err)
			defer func() {
				assert.NoError(t, runtimeService.RemoveContainer(cn))
			}()

			require.NoError(t, runtimeService.StartContainer(cn))
			defer func() {
				assert.NoError(t, runtimeService.StopContainer(cn, 30))
			}()

			status, err := runtimeService.ContainerStatus(cn)
			require.NoError(t, err)
			assert.Equal(t, status.GetState(), runtime.ContainerState_CONTAINER_RUNNING)

			// Execute a command to verify if cgroup is writable
			_, stderr, err := runtimeService.ExecSync(cn, []string{"mkdir", "sys/fs/cgroup/dummy-group"}, 2)
			if testCase.expectWritable {
				require.NoError(t, err)
				require.Empty(t, stderr)
			} else {
				require.Error(t, err)
				require.Contains(t, string(stderr), "mkdir: can't create directory 'sys/fs/cgroup/dummy-group': Read-only file system")
			}
		})
	}
}

func TestContainerCgroupMountMode(t *testing.T) {
	if cgroups.Mode() != cgroups.Unified {
		t.Skip("requires cgroup v2")
	}

	mountInfo, err := mount.Lookup("/sys/fs/cgroup")
	require.NoError(t, err)
	if !slices.Contains(strings.Split(mountInfo.VFSOptions, ","), "nsdelegate") {
		t.Skip("requires /sys/fs/cgroup to be mounted with nsdelegate")
	}

	testCases := []struct {
		name           string
		ns             string
		privileged     bool
		mountMode      runtime.CgroupMountMode
		expectWritable bool
		expectErr      string
	}{
		{
			name:           "read-write cgroup",
			ns:             "cgroup-mount-mode-readwrite",
			mountMode:      runtime.CgroupMountMode_CGROUP_MOUNT_MODE_READ_WRITE,
			expectWritable: true,
		},
		{
			name:           "readonly cgroup",
			ns:             "cgroup-mount-mode-readonly",
			mountMode:      runtime.CgroupMountMode_CGROUP_MOUNT_MODE_READ_ONLY,
			expectWritable: false,
		},
		{
			name:       "readonly cgroup rejected for privileged container",
			ns:         "cgroup-mount-mode-readonly-privileged",
			privileged: true,
			mountMode:  runtime.CgroupMountMode_CGROUP_MOUNT_MODE_READ_ONLY,
			expectErr:  "read-only cgroups are not supported for privileged containers",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			if testCase.mountMode == runtime.CgroupMountMode_CGROUP_MOUNT_MODE_READ_WRITE {
				if _, err := exec.LookPath("criu"); err == nil {
					t.Skip("containerd refuses read-write cgroup mounts while CRIU is enabled")
				}
			}

			t.Log("Create a pod sandbox")
			sb, sbConfig := PodSandboxConfigWithCleanup(t, "sandbox", testCase.ns, WithPodSecurityContext(testCase.privileged))

			testImage := images.Get(images.BusyBox)
			EnsureImageExists(t, testImage)

			t.Log("Create a container requesting the cgroup mount mode")
			cnConfig := ContainerConfig(
				"cgroup-mount-mode-test",
				testImage,
				WithCommand("sh", "-c", "sleep 1d"),
				WithSecurityContext(testCase.privileged),
				WithCgroupMountMode(testCase.mountMode),
			)
			cn, err := runtimeService.CreateContainer(sb, cnConfig, sbConfig)
			if testCase.expectErr != "" {
				require.ErrorContains(t, err, testCase.expectErr)
				return
			}
			require.NoError(t, err)
			defer func() {
				assert.NoError(t, runtimeService.RemoveContainer(cn))
			}()

			require.NoError(t, runtimeService.StartContainer(cn))
			defer func() {
				assert.NoError(t, runtimeService.StopContainer(cn, 30))
			}()

			_, stderr, err := runtimeService.ExecSync(cn, []string{"mkdir", "/sys/fs/cgroup/dummy-group"}, 2*time.Second)
			if testCase.expectWritable {
				require.NoError(t, err)
				require.Empty(t, stderr)

				// With nsdelegate, a container cannot change the resource limits of its own cgroup.
				_, stderr, err = runtimeService.ExecSync(cn, []string{"sh", "-c", "echo max > /sys/fs/cgroup/memory.max"}, 2*time.Second)
				require.Error(t, err)
				require.Contains(t, string(stderr), "Operation not permitted")
			} else {
				require.Error(t, err)
				require.Contains(t, string(stderr), "Read-only file system")
			}
		})
	}
}

func TestCgroupMountModeAdvertised(t *testing.T) {
	t.Log("Get the advertised runtime features")
	status, err := runtimeService.Status()
	require.NoError(t, err)
	advertised := status.GetFeatures().GetCgroupMountMode()

	t.Log("Create a pod sandbox")
	sb, sbConfig := PodSandboxConfigWithCleanup(t, "sandbox", "cgroup-mount-mode-advertised")

	testImage := images.Get(images.BusyBox)
	EnsureImageExists(t, testImage)

	t.Log("Create a container requesting a read-write cgroup mount")
	cnConfig := ContainerConfig(
		"cgroup-mount-mode-advertised-test",
		testImage,
		WithCommand("sh", "-c", "sleep 1d"),
		WithCgroupMountMode(runtime.CgroupMountMode_CGROUP_MOUNT_MODE_READ_WRITE),
	)
	cn, err := runtimeService.CreateContainer(sb, cnConfig, sbConfig)
	if err == nil {
		defer func() {
			assert.NoError(t, runtimeService.RemoveContainer(cn))
		}()
	}

	if advertised {
		require.NoError(t, err, "cgroup_mount_mode is advertised")
	} else {
		require.Error(t, err, "cgroup_mount_mode is not advertised")
	}
}
