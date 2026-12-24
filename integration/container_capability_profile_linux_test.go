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
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/integration/images"
	"github.com/containerd/containerd/v2/integration/internal/daemon"
	"github.com/containerd/containerd/v2/integration/remote"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/pkg/oci"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func TestContainerCapabilityProfiles(t *testing.T) {
	const reducedMask = uint64(1<<unix.CAP_NET_RAW | 1<<unix.CAP_MKNOD | 1<<unix.CAP_AUDIT_WRITE | 1<<unix.CAP_SETFCAP)
	for _, tc := range []struct {
		name        string
		profile     string
		baseSpec    bool
		capability  *runtime.Capability
		want        uint64
		wantBindCap bool
	}{
		{name: "default", profile: "default", want: reducedMask, wantBindCap: true},
		{name: "reduced", profile: "reduced", wantBindCap: true},
		{
			name: "reduced with CRI add and drop", profile: "reduced",
			capability: &runtime.Capability{AddCapabilities: []string{"NET_RAW"}, DropCapabilities: []string{"NET_BIND_SERVICE"}},
			want:       1 << unix.CAP_NET_RAW,
		},
		{name: "base spec overrides reduced", profile: "reduced", baseSpec: true, want: 1 << unix.CAP_NET_RAW, wantBindCap: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			baseSpecPath := ""
			if tc.baseSpec {
				ctx := namespaces.WithNamespace(context.Background(), "k8s.io")
				spec, err := oci.GenerateSpec(ctx, nil, &containers.Container{ID: "base"},
					oci.WithCapabilities([]string{"CAP_CHOWN", "CAP_NET_RAW", "CAP_NET_BIND_SERVICE"}))
				require.NoError(t, err)
				data, err := json.Marshal(spec)
				require.NoError(t, err)
				baseSpecPath = filepath.Join(t.TempDir(), "base.json")
				require.NoError(t, os.WriteFile(baseSpecPath, data, 0600))
			}
			ctrd := daemon.Run(t, daemon.Config{
				Dir: t.TempDir(),
				ConfigTOML: fmt.Appendf(nil, `
version = 3
[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.runc]
  capability_profile = %q
  base_runtime_spec = %q
`, tc.profile, baseSpecPath),
			}, daemon.CRIReady)

			service, err := remote.NewRuntimeService(ctrd.Address(), time.Minute)
			require.NoError(t, err)
			t.Cleanup(func() {
				cleanupPods(t, service)
				assert.NoError(t, service.Close(context.Background()))
			})

			image := images.Get(images.BusyBox)
			pullImagesByCRI(t, newCRIImageService(t, ctrd.Address()), image)

			sandboxConfig := &runtime.PodSandboxConfig{
				Metadata: &runtime.PodSandboxMetadata{Name: "sandbox", Namespace: "capability-profile"},
				Linux: &runtime.LinuxPodSandboxConfig{
					SecurityContext: &runtime.LinuxSandboxSecurityContext{
						NamespaceOptions: &runtime.NamespaceOption{Network: runtime.NamespaceMode_NODE},
					},
				},
			}
			sandbox, err := service.RunPodSandbox(sandboxConfig, "")
			require.NoError(t, err)
			container, err := service.CreateContainer(sandbox, &runtime.ContainerConfig{
				Metadata: &runtime.ContainerMetadata{Name: "capability-profile"},
				Image:    &runtime.ImageSpec{Image: image},
				Command:  []string{"sh", "-c", "sleep 1d"},
				Linux: &runtime.LinuxContainerConfig{
					SecurityContext: &runtime.LinuxContainerSecurityContext{Capabilities: tc.capability},
				},
			}, sandboxConfig)
			require.NoError(t, err)
			require.NoError(t, service.StartContainer(container))

			stdout, stderr, err := service.ExecSync(container, []string{"cat", "/proc/self/status"}, 10*time.Second)
			require.NoError(t, err, "%s", stderr)
			fields := make(map[string]uint64)
			for line := range strings.SplitSeq(string(stdout), "\n") {
				name, value, ok := strings.Cut(line, ":\t")
				if !ok || (name != "CapBnd" && name != "CapEff" && name != "CapPrm") {
					continue
				}
				fields[name], err = strconv.ParseUint(strings.TrimSpace(value), 16, 64)
				require.NoError(t, err)
			}
			for _, name := range []string{"CapBnd", "CapEff", "CapPrm"} {
				value, ok := fields[name]
				require.True(t, ok, "missing %s in /proc/self/status", name)
				assert.Equal(t, tc.want, value&reducedMask, name)
				assert.Equal(t, tc.wantBindCap, value&(1<<unix.CAP_NET_BIND_SERVICE) != 0, name)
			}
		})
	}
}
