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
	"testing"

	"github.com/opencontainers/runtime-spec/specs-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"

	runcoptions "github.com/containerd/containerd/api/types/runc/options"
	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/pkg/oci"
	"github.com/containerd/containerd/v2/plugins"
)

type fakeSpecContainer struct {
	containerd.Container
	spec *oci.Spec
}

func (c *fakeSpecContainer) Spec(context.Context) (*oci.Spec, error) {
	return c.spec, nil
}

func TestUpdateContainerIOOwner(t *testing.T) {
	cntr := &fakeSpecContainer{spec: &oci.Spec{
		Process: &specs.Process{User: specs.User{UID: 1000, GID: 2000}},
		Linux: &specs.Linux{
			UIDMappings: []specs.LinuxIDMapping{{ContainerID: 0, HostID: 65536, Size: 65536}},
			GIDMappings: []specs.LinuxIDMapping{{ContainerID: 0, HostID: 131072, Size: 65536}},
		},
	}}

	for _, tc := range []struct {
		name        string
		runtimeName string
		mode        runtime.NamespaceMode
		expected    *runcoptions.Options
	}{
		{
			name:        "runc in a pod user namespace",
			runtimeName: plugins.RuntimeRuncV2,
			mode:        runtime.NamespaceMode_POD,
			expected:    &runcoptions.Options{IoUid: 66536, IoGid: 133072},
		},
		{
			name:        "runc in the node user namespace",
			runtimeName: plugins.RuntimeRuncV2,
			mode:        runtime.NamespaceMode_NODE,
		},
		{
			name:        "other runtime in a pod user namespace",
			runtimeName: "io.containerd.runsc.v1",
			mode:        runtime.NamespaceMode_POD,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := &runtime.ContainerConfig{Linux: &runtime.LinuxContainerConfig{
				SecurityContext: &runtime.LinuxContainerSecurityContext{
					NamespaceOptions: &runtime.NamespaceOption{
						UsernsOptions: &runtime.UserNamespace{Mode: tc.mode},
					},
				},
			}}
			opts, err := updateContainerIOOwner(t.Context(), cntr, tc.runtimeName, config)
			require.NoError(t, err)

			info := &containerd.TaskInfo{}
			for _, o := range opts {
				require.NoError(t, o(t.Context(), nil, info))
			}
			if tc.expected == nil {
				assert.Nil(t, info.Options)
				return
			}
			got, ok := info.Options.(*runcoptions.Options)
			require.True(t, ok, "unexpected options type %T", info.Options)
			assert.Equal(t, tc.expected.IoUid, got.IoUid)
			assert.Equal(t, tc.expected.IoGid, got.IoGid)
		})
	}
}
