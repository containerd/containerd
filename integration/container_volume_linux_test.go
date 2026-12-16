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
	"testing"

	"github.com/containerd/containerd/v2/integration/images"
	"github.com/containerd/containerd/v2/integration/internal/daemon"
	"github.com/containerd/containerd/v2/pkg/kernelversion"
	criruntime "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func TestRunContainerWithVolatileOption(t *testing.T) {
	if ok, err := kernelversion.GreaterEqualThan(kernelversion.KernelVersion{
		Kernel: 5,
		Major:  10,
	}); !ok {
		t.Skipf("Only test it when kernel >= 5.10: %v", err)
	}

	t.Log("Starting containerd with volatile option")
	ctrd := daemon.Run(t, daemon.Config{
		Dir: t.TempDir(),
		ConfigTOML: []byte(`
version = 3

[plugins.'io.containerd.internal.v1.cri']
  ignore_image_defined_volumes = false

[plugins."io.containerd.snapshotter.v1.overlayfs"]
    mount_options = ["volatile"]
`),
	}, daemon.CRIReady)
	t.Cleanup(func() {
		t.Log("Cleanup all the pods")
		cleanupPods(t, newCRIRuntimeService(t, ctrd.Address()))
	})

	imageName := images.Get(images.VolumeOwnership)
	pullImagesByCRI(t, newCRIImageService(t, ctrd.Address()), imageName)

	podCtx := newPodTCtx(t, newCRIRuntimeService(t, ctrd.Address()), "running-pod", "sandbox")

	podCtx.createContainer("running", imageName,
		criruntime.ContainerState_CONTAINER_RUNNING,
		WithCommand("sleep", "1d"))
}
