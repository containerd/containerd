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
	"testing"
	"time"

	"github.com/containerd/cgroups/v3"
	"github.com/containerd/containerd/v2/integration/images"
	"github.com/containerd/containerd/v2/integration/internal/daemon"
	"github.com/containerd/containerd/v2/integration/remote"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func newContainerdProcess(t *testing.T, cgroupWritable bool) *daemon.Daemon {
	return daemon.Run(t, daemon.Config{
		Dir: t.TempDir(),
		ConfigTOML: fmt.Appendf(nil, `
version = 3

[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.runc]
  cgroup_writable = %t
`,
			cgroupWritable),
	}, daemon.CRIReady)
}

func TestContainerCgroupWritable(t *testing.T) {
	if cgroups.Mode() != cgroups.Unified {
		t.Skip("requires cgroup v2")
	}

	testCases := []struct {
		name           string
		cgroupWritable bool
	}{
		{
			name:           "writable cgroup",
			cgroupWritable: true,
		},
		{
			name:           "readonly cgroup",
			cgroupWritable: false,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			ctrd := newContainerdProcess(t, testCase.cgroupWritable)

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
			if testCase.cgroupWritable {
				require.NoError(t, err)
				require.Empty(t, stderr)
			} else {
				require.Error(t, err)
				require.Contains(t, string(stderr), "mkdir: can't create directory 'sys/fs/cgroup/dummy-group': Read-only file system")
			}
		})
	}
}
