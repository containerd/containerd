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

package fault

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	runtimeapi "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func TestSandboxInterceptor(t *testing.T) {
	sb := NewSandbox(t.TempDir())
	interceptor := sb.UnaryClientInterceptor()
	noop := func(context.Context, string, any, any, *grpc.ClientConn, ...grpc.CallOption) error { return nil }
	call := func(req *runtimeapi.RunPodSandboxRequest) {
		t.Helper()
		require.NoError(t, interceptor(t.Context(), "/runtime.v1.RuntimeService/RunPodSandbox", req, nil, nil, noop))
	}

	req := &runtimeapi.RunPodSandboxRequest{Config: &runtimeapi.PodSandboxConfig{}}
	call(req)
	require.Empty(t, req.Config.Annotations)

	restorer, err := sb.Inject(t.Context())
	require.NoError(t, err)

	req = &runtimeapi.RunPodSandboxRequest{Config: &runtimeapi.PodSandboxConfig{}}
	call(req)
	require.NotEmpty(t, req.Config.Annotations)

	require.NoError(t, restorer.Restore(t.Context()))
	req = &runtimeapi.RunPodSandboxRequest{Config: &runtimeapi.PodSandboxConfig{}}
	call(req)
	require.Empty(t, req.Config.Annotations)
}

func TestCNIRuleSkipsHostNetwork(t *testing.T) {
	podNet := &runtimeapi.PodSandboxConfig{}
	hostNet := &runtimeapi.PodSandboxConfig{
		Linux: &runtimeapi.LinuxPodSandboxConfig{
			SecurityContext: &runtimeapi.LinuxSandboxSecurityContext{
				NamespaceOptions: &runtimeapi.NamespaceOption{Network: runtimeapi.NamespaceMode_NODE},
			},
		},
	}

	require.True(t, cniRule{}.match(podNet))
	require.False(t, cniRule{}.match(hostNet))
	require.True(t, shimRule{}.match(hostNet))
}
