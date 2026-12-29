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

package opts

import (
	"context"
	"sort"
	"testing"

	runtimespec "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/stretchr/testify/assert"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func TestOrderedMounts(t *testing.T) {
	mounts := []*runtime.Mount{
		{ContainerPath: "/a/b/c"},
		{ContainerPath: "/a/b"},
		{ContainerPath: "/a/b/c/d"},
		{ContainerPath: "/a"},
		{ContainerPath: "/b"},
		{ContainerPath: "/b/c"},
	}
	expected := []*runtime.Mount{
		{ContainerPath: "/a"},
		{ContainerPath: "/b"},
		{ContainerPath: "/a/b"},
		{ContainerPath: "/b/c"},
		{ContainerPath: "/a/b/c"},
		{ContainerPath: "/a/b/c/d"},
	}
	sort.Stable(orderedMounts(mounts))
	assert.Equal(t, expected, mounts)
}

func TestWithCapabilitiesCapPrefix(t *testing.T) {
	testSpec := func() *runtimespec.Spec {
		return &runtimespec.Spec{
			Process: &runtimespec.Process{
				Capabilities: &runtimespec.LinuxCapabilities{
					Bounding: []string{"CAP_NET_RAW", "CAP_CHOWN"},
				},
			},
		}
	}

	t.Run("drop capability with CAP_ prefix", func(t *testing.T) {
		sc := &runtime.LinuxContainerSecurityContext{
			Capabilities: &runtime.Capability{
				DropCapabilities: []string{"CAP_NET_RAW"},
			},
		}
		spec := testSpec()
		assert.NoError(t, WithCapabilities(sc, nil)(context.Background(), nil, nil, spec))
		assert.NotContains(t, spec.Process.Capabilities.Bounding, "CAP_NET_RAW")
		assert.Contains(t, spec.Process.Capabilities.Bounding, "CAP_CHOWN")
	})

	t.Run("drop capability without CAP_ prefix", func(t *testing.T) {
		sc := &runtime.LinuxContainerSecurityContext{
			Capabilities: &runtime.Capability{
				DropCapabilities: []string{"NET_RAW"},
			},
		}
		spec := testSpec()
		assert.NoError(t, WithCapabilities(sc, nil)(context.Background(), nil, nil, spec))
		assert.NotContains(t, spec.Process.Capabilities.Bounding, "CAP_NET_RAW")
		assert.Contains(t, spec.Process.Capabilities.Bounding, "CAP_CHOWN")
	})

	t.Run("add capability with CAP_ prefix", func(t *testing.T) {
		sc := &runtime.LinuxContainerSecurityContext{
			Capabilities: &runtime.Capability{
				AddCapabilities: []string{"CAP_SYS_ADMIN"},
			},
		}
		spec := testSpec()
		assert.NoError(t, WithCapabilities(sc, nil)(context.Background(), nil, nil, spec))
		assert.Contains(t, spec.Process.Capabilities.Bounding, "CAP_SYS_ADMIN")
		assert.NotContains(t, spec.Process.Capabilities.Bounding, "CAP_CAP_SYS_ADMIN")
		assert.NotContains(t, spec.Process.Capabilities.Ambient, "CAP_CAP_SYS_ADMIN")
	})
}
