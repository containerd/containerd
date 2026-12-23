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
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"

	runcoptions "github.com/containerd/containerd/api/types/runc/options"
	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/sandbox"
	podsandboxtypes "github.com/containerd/containerd/v2/internal/cri/server/podsandbox/types"
	sandboxstore "github.com/containerd/containerd/v2/internal/cri/store/sandbox"
	"github.com/containerd/errdefs"
	"github.com/containerd/typeurl/v2"
)

func TestPodSandboxStatus(t *testing.T) {
	const (
		id = "test-id"
		ip = "10.10.10.10"
	)
	idmap := []*runtime.IDMapping{
		{
			ContainerId: 0,
			HostId:      100,
			Length:      1,
		},
	}
	additionalIPs := []string{"8.8.8.8", "2001:db8:85a3::8a2e:370:7334"}
	createdAt := time.Now()
	config := &runtime.PodSandboxConfig{
		Metadata: &runtime.PodSandboxMetadata{
			Name:      "test-name",
			Uid:       "test-uid",
			Namespace: "test-ns",
			Attempt:   1,
		},
		Linux: &runtime.LinuxPodSandboxConfig{
			SecurityContext: &runtime.LinuxSandboxSecurityContext{
				NamespaceOptions: &runtime.NamespaceOption{
					Network: runtime.NamespaceMode_NODE,
					Pid:     runtime.NamespaceMode_CONTAINER,
					Ipc:     runtime.NamespaceMode_POD,
					UsernsOptions: &runtime.UserNamespace{
						Uids: idmap,
						Gids: idmap,
						Mode: runtime.NamespaceMode_POD,
					},
				},
			},
		},
		Labels:      map[string]string{"a": "b"},
		Annotations: map[string]string{"c": "d"},
	}
	metadata := sandboxstore.Metadata{
		ID:             id,
		Name:           "test-name",
		Config:         config,
		RuntimeHandler: "test-runtime-handler",
	}

	expected := &runtime.PodSandboxStatus{
		Id:        id,
		Metadata:  config.GetMetadata(),
		CreatedAt: createdAt.UnixNano(),
		Network: &runtime.PodSandboxNetworkStatus{
			Ip: ip,
			AdditionalIps: []*runtime.PodIP{
				{
					Ip: additionalIPs[0],
				},
				{
					Ip: additionalIPs[1],
				},
			},
		},
		Linux: &runtime.LinuxPodSandboxStatus{
			Namespaces: &runtime.Namespace{
				Options: &runtime.NamespaceOption{
					Network: runtime.NamespaceMode_NODE,
					Pid:     runtime.NamespaceMode_CONTAINER,
					Ipc:     runtime.NamespaceMode_POD,
					UsernsOptions: &runtime.UserNamespace{
						Uids: idmap,
						Gids: idmap,
						Mode: runtime.NamespaceMode_POD,
					},
				},
			},
		},
		Labels:         config.GetLabels(),
		Annotations:    config.GetAnnotations(),
		RuntimeHandler: "test-runtime-handler",
	}
	for _, test := range []struct {
		desc          string
		state         string
		expectedState runtime.PodSandboxState
	}{
		{
			desc:          "sandbox state ready",
			state:         sandboxstore.StateReady.String(),
			expectedState: runtime.PodSandboxState_SANDBOX_READY,
		},
		{
			desc:          "sandbox state not ready",
			state:         sandboxstore.StateNotReady.String(),
			expectedState: runtime.PodSandboxState_SANDBOX_NOTREADY,
		},
		{
			desc:          "sandbox state unknown",
			state:         sandboxstore.StateUnknown.String(),
			expectedState: runtime.PodSandboxState_SANDBOX_NOTREADY,
		},
	} {
		t.Run(test.desc, func(t *testing.T) {
			expected.State = test.expectedState
			got := toCRISandboxStatus(metadata, test.state, createdAt, ip, additionalIPs)
			assert.Equal(t, expected, got)
		})
	}
}

func TestSetUpdatedResources(t *testing.T) {
	overhead := &runtime.LinuxContainerResources{
		CpuPeriod: 100,
	}
	resources := &runtime.LinuxContainerResources{
		CpuPeriod: 200,
	}

	tests := []struct {
		desc            string
		status          sandboxstore.Status
		info            map[string]string
		expectOverhead  *runtime.LinuxContainerResources
		expectResources *runtime.LinuxContainerResources
		expectErr       bool
	}{
		{
			desc: "should update info with resources",
			status: sandboxstore.Status{
				Overhead:  &runtime.ContainerResources{Linux: overhead},
				Resources: &runtime.ContainerResources{Linux: resources},
			},
			info: map[string]string{
				"info": `{"pid": 1234}`,
			},
			expectOverhead:  overhead,
			expectResources: resources,
		},
		{
			desc:   "should not update if resources are nil",
			status: sandboxstore.Status{},
			info: map[string]string{
				"info": `{"pid": 1234}`,
			},
			expectOverhead:  nil,
			expectResources: nil,
		},
		{
			desc:   "should return error on invalid json",
			status: sandboxstore.Status{},
			info: map[string]string{
				"info": `invalid-json`,
			},
			expectErr: true,
		},
		{
			desc:            "should handle nil info map gracefully",
			status:          sandboxstore.Status{},
			info:            nil,
			expectOverhead:  nil,
			expectResources: nil,
		},
	}

	for _, test := range tests {
		t.Run(test.desc, func(t *testing.T) {
			sb := sandboxstore.NewSandbox(sandboxstore.Metadata{}, test.status)
			err := setUpdatedResources(context.Background(), sb, test.info)
			if test.expectErr {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)

			if test.info == nil {
				return
			}

			var info podsandboxtypes.SandboxInfo
			err = json.Unmarshal([]byte(test.info["info"]), &info)
			assert.NoError(t, err)

			if test.expectOverhead != nil {
				assert.Equal(t, test.expectOverhead, info.Overhead.Linux)
			} else {
				assert.Nil(t, info.Overhead)
			}

			if test.expectResources != nil {
				assert.Equal(t, test.expectResources, info.Resources.Linux)
			} else {
				assert.Nil(t, info.Resources)
			}

			// Verify original fields are preserved
			if test.desc == "should update info with resources" {
				assert.Equal(t, uint32(1234), info.Pid)
			}
		})
	}
}

func TestPodSandboxStatusInfo(t *testing.T) {
	const (
		ready    = "SANDBOX_READY"
		notReady = "SANDBOX_NOTREADY"
	)
	options, err := typeurl.MarshalAnyToProto(&runcoptions.Options{BinaryName: "runc"})
	require.NoError(t, err)
	record := &sandbox.Sandbox{
		ID:      "test-id",
		Runtime: sandbox.RuntimeOpts{Name: "io.containerd.runc.v2", Options: options},
	}
	createdAt := time.Now()

	type sandboxInfo struct {
		podsandboxtypes.SandboxInfo
		RuntimeOptions *runcoptions.Options `json:"runtimeOptions"`
	}
	for _, test := range []struct {
		desc       string
		status     sandbox.ControllerStatus
		statusErr  error
		store      *fakeSandboxStore
		notVerbose bool

		expectedState   runtime.PodSandboxState
		expectedStatus  string
		expectedRuntime string
		expectedImage   string
	}{
		{
			desc: "a ready sandbox without info from the controller",
			status: sandbox.ControllerStatus{
				State:     ready,
				CreatedAt: createdAt,
				Info:      map[string]string{"shim/key": "value"},
			},
			store:           &fakeSandboxStore{sandbox: record},
			expectedState:   runtime.PodSandboxState_SANDBOX_READY,
			expectedStatus:  "running",
			expectedRuntime: "io.containerd.runc.v2",
		},
		{
			desc:            "a stopped sandbox without info from the controller",
			status:          sandbox.ControllerStatus{State: notReady, CreatedAt: createdAt},
			store:           &fakeSandboxStore{sandbox: record},
			expectedState:   runtime.PodSandboxState_SANDBOX_NOTREADY,
			expectedStatus:  "deleted",
			expectedRuntime: "io.containerd.runc.v2",
		},
		{
			desc:            "a sandbox the controller does not have",
			statusErr:       errdefs.ErrNotFound,
			store:           &fakeSandboxStore{sandbox: record},
			expectedState:   runtime.PodSandboxState_SANDBOX_NOTREADY,
			expectedStatus:  "deleted",
			expectedRuntime: "io.containerd.runc.v2",
		},
		{
			desc: "info from the controller is kept",
			status: sandbox.ControllerStatus{
				State:     ready,
				CreatedAt: createdAt,
				Info:      map[string]string{"info": `{"processStatus":"paused","image":"test-image"}`},
			},
			store:          &fakeSandboxStore{sandbox: record},
			expectedState:  runtime.PodSandboxState_SANDBOX_READY,
			expectedStatus: "paused",
			expectedImage:  "test-image",
		},
		{
			desc:           "a sandbox record that is not in the store",
			status:         sandbox.ControllerStatus{State: ready, CreatedAt: createdAt},
			store:          &fakeSandboxStore{getErr: errdefs.ErrNotFound},
			expectedState:  runtime.PodSandboxState_SANDBOX_READY,
			expectedStatus: "running",
		},
		{
			desc:           "a sandbox record that cannot be read",
			status:         sandbox.ControllerStatus{State: ready, CreatedAt: createdAt},
			store:          &fakeSandboxStore{getErr: errors.New("store error")},
			expectedState:  runtime.PodSandboxState_SANDBOX_READY,
			expectedStatus: "running",
		},
		{
			desc:          "a request that is not verbose",
			status:        sandbox.ControllerStatus{State: ready, CreatedAt: createdAt},
			store:         &fakeSandboxStore{sandbox: record},
			notVerbose:    true,
			expectedState: runtime.PodSandboxState_SANDBOX_READY,
		},
	} {
		t.Run(test.desc, func(t *testing.T) {
			c := newTestCRIService(func(service *criService) {
				client, err := containerd.New("", containerd.WithServices(containerd.WithSandboxStore(test.store)))
				require.NoError(t, err)
				service.client = client
				service.sandboxService = &statusSandboxService{status: func(context.Context, string) (sandbox.ControllerStatus, error) {
					return test.status, test.statusErr
				}}
			})
			resources := &runtime.ContainerResources{Linux: &runtime.LinuxContainerResources{CpuPeriod: 200}}
			// The pod uses the network of the node, so that it does not need
			// a network namespace.
			require.NoError(t, c.sandboxStore.Add(sandboxstore.NewSandbox(sandboxstore.Metadata{
				ID: "test-id",
				Config: &runtime.PodSandboxConfig{
					Hostname: "test-hostname",
					Linux: &runtime.LinuxPodSandboxConfig{SecurityContext: &runtime.LinuxSandboxSecurityContext{
						NamespaceOptions: &runtime.NamespaceOption{Network: runtime.NamespaceMode_NODE},
					}},
					Windows: &runtime.WindowsPodSandboxConfig{SecurityContext: &runtime.WindowsSandboxSecurityContext{
						HostProcess: true,
					}},
				},
			}, sandboxstore.Status{CreatedAt: createdAt, Resources: resources})))

			resp, err := c.PodSandboxStatus(context.Background(), &runtime.PodSandboxStatusRequest{
				PodSandboxId: "test-id",
				Verbose:      !test.notVerbose,
			})
			require.NoError(t, err)
			assert.Equal(t, test.expectedState, resp.GetStatus().GetState())
			for key, value := range test.status.Info {
				if key != "info" {
					assert.Equal(t, value, resp.GetInfo()[key])
				}
			}

			var info sandboxInfo
			require.NoError(t, json.Unmarshal([]byte(resp.GetInfo()["info"]), &info))
			assert.Equal(t, test.expectedStatus, info.Status)
			assert.Equal(t, test.expectedRuntime, info.RuntimeType)
			assert.Equal(t, test.expectedImage, info.Image)
			assert.Equal(t, int64(200), info.Resources.GetLinux().GetCpuPeriod())
			if test.expectedRuntime != "" {
				assert.Equal(t, "runc", info.RuntimeOptions.GetBinaryName())
			} else {
				assert.Nil(t, info.RuntimeOptions)
			}
			if test.expectedStatus != "" && test.expectedImage == "" {
				assert.Equal(t, "test-hostname", info.Config.GetHostname())
				assert.Equal(t, "test-id", info.Metadata.ID)
			}
		})
	}
}
