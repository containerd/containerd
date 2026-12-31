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

package podsandbox

import (
	"testing"

	hcsshimannotations "github.com/Microsoft/hcsshim/pkg/annotations"
	imagespec "github.com/opencontainers/image-spec/specs-go/v1"
	runtimespec "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/stretchr/testify/assert"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/containerd/containerd/v2/internal/cri/annotations"
	criconfig "github.com/containerd/containerd/v2/internal/cri/config"
	"github.com/containerd/containerd/v2/internal/cri/opts"
)

func getRunPodSandboxTestData(criCfg criconfig.Config) (*runtime.PodSandboxConfig, *imagespec.ImageConfig, func(*testing.T, string, *runtimespec.Spec)) {
	config := &runtime.PodSandboxConfig{
		Metadata: &runtime.PodSandboxMetadata{
			Name:      "test-name",
			Uid:       "test-uid",
			Namespace: "test-ns",
			Attempt:   1,
		},
		Hostname:     "test-hostname",
		LogDirectory: "test-log-directory",
		Labels:       map[string]string{"a": "b"},
		Annotations:  map[string]string{"c": "d"},
		Windows: &runtime.WindowsPodSandboxConfig{
			SecurityContext: &runtime.WindowsSandboxSecurityContext{
				RunAsUsername:  "test-user",
				CredentialSpec: "{\"test\": \"spec\"}",
				HostProcess:    false,
			},
		},
	}
	imageConfig := &imagespec.ImageConfig{
		Env:        []string{"a=b", "c=d"},
		Entrypoint: []string{"/pause"},
		Cmd:        []string{"forever"},
		WorkingDir: "/workspace",
		User:       "test-image-user",
	}
	specCheck := func(t *testing.T, id string, spec *runtimespec.Spec) {
		assert.Equal(t, "test-hostname", spec.Hostname)
		assert.Nil(t, spec.Root)
		assert.Contains(t, spec.Process.Env, "a=b", "c=d")
		assert.Equal(t, []string{"/pause", "forever"}, spec.Process.Args)
		assert.Equal(t, "/workspace", spec.Process.Cwd)
		assert.EqualValues(t, *spec.Windows.Resources.CPU.Shares, opts.DefaultSandboxCPUshares)

		// Also checks if override of the image configs user is behaving.
		t.Logf("Check username")
		assert.Contains(t, spec.Process.User.Username, "test-user")

		t.Logf("Check credential spec")
		assert.Contains(t, spec.Windows.CredentialSpec, "{\"test\": \"spec\"}")

		t.Logf("Check PodSandbox annotations")
		assert.Contains(t, spec.Annotations, annotations.SandboxID)
		assert.EqualValues(t, spec.Annotations[annotations.SandboxID], id)

		assert.Contains(t, spec.Annotations, annotations.ContainerType)
		assert.EqualValues(t, spec.Annotations[annotations.ContainerType], annotations.ContainerTypeSandbox)

		assert.Contains(t, spec.Annotations, annotations.SandboxNamespace)
		assert.EqualValues(t, spec.Annotations[annotations.SandboxNamespace], "test-ns")

		assert.Contains(t, spec.Annotations, annotations.SandboxUID)
		assert.EqualValues(t, spec.Annotations[annotations.SandboxUID], "test-uid")

		assert.Contains(t, spec.Annotations, annotations.SandboxName)
		assert.EqualValues(t, spec.Annotations[annotations.SandboxName], "test-name")

		assert.Contains(t, spec.Annotations, annotations.SandboxLogDir)
		assert.EqualValues(t, spec.Annotations[annotations.SandboxLogDir], "test-log-directory")

		assert.Contains(t, spec.Annotations, annotations.WindowsHostProcess)
		assert.EqualValues(t, spec.Annotations[annotations.WindowsHostProcess], "false")
	}
	return config, imageConfig, specCheck
}

func TestSandboxWindowsNetworkNamespace(t *testing.T) {
	testID := "test-id"
	nsPath := "test-cni"
	c := newControllerService()

	config, imageConfig, specCheck := getRunPodSandboxTestData(c.config)
	spec, err := c.sandboxContainerSpec(testID, config, imageConfig, nsPath, "", nil)
	assert.NoError(t, err)
	assert.NotNil(t, spec)
	specCheck(t, testID, spec)
	assert.NotNil(t, spec.Windows)
	assert.NotNil(t, spec.Windows.Network)
	assert.Equal(t, nsPath, spec.Windows.Network.NetworkNamespace)
}

func TestSandboxWindowsSkipPauseContainer(t *testing.T) {
	for _, testCase := range []struct {
		name        string
		nsPath      string
		policy      string
		hostProcess bool
		passthrough bool
		want        bool
	}{
		{name: "opt in without passthrough", nsPath: "test-cni", policy: "true", want: true},
		{name: "opt in with passthrough", nsPath: "test-cni", policy: "true", passthrough: true, want: true},
		{name: "real pause", nsPath: "test-cni", policy: "false", passthrough: true},
		{name: "internal annotation alone", nsPath: "test-cni", passthrough: true},
		{name: "no private namespace", policy: "true", passthrough: true},
		{name: "host process", hostProcess: true, policy: "true", passthrough: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			c := newControllerService()
			config, imageConfig, _ := getRunPodSandboxTestData(c.config)
			config.Windows.SecurityContext.HostProcess = testCase.hostProcess
			if testCase.policy != "" {
				config.Annotations[annotations.WindowsSkipPauseContainer] = testCase.policy
			}
			var passthrough []string
			if testCase.passthrough {
				config.Annotations[hcsshimannotations.WCOWReadyOnCreate] = "true"
				passthrough = []string{hcsshimannotations.WCOWReadyOnCreate, annotations.WindowsSkipPauseContainer, "c"}
			}
			spec, err := c.sandboxContainerSpec("test-id", config, imageConfig, testCase.nsPath, "", passthrough)
			if err != nil {
				t.Fatal(err)
			}
			if testCase.passthrough {
				assert.Equal(t, "d", spec.Annotations["c"])
			}
			assert.NotContains(t, spec.Annotations, annotations.WindowsSkipPauseContainer)
			if testCase.want {
				assert.Equal(t, "true", spec.Annotations[hcsshimannotations.WCOWReadyOnCreate])
			} else {
				assert.NotContains(t, spec.Annotations, hcsshimannotations.WCOWReadyOnCreate)
			}
		})
	}
}
