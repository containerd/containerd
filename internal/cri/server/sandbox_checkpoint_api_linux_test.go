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

package server

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/containerd/containerd/v2/core/sandbox"
	criconfig "github.com/containerd/containerd/v2/internal/cri/config"
	"github.com/containerd/containerd/v2/internal/cri/server/podoperation"
	containerstore "github.com/containerd/containerd/v2/internal/cri/store/container"
	sandboxstore "github.com/containerd/containerd/v2/internal/cri/store/sandbox"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/errdefs"
	"github.com/containerd/typeurl/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// The CRI entry points reach the sandbox controller only on Linux; other
// platforms report the Pod checkpoint APIs as unimplemented.

func TestCheckpointPodPassesDataToSelectedController(t *testing.T) {
	var gotID string
	var gotOptions sandbox.PodCheckpointOptions
	controller := &checkpointControllerStub{
		supportsCancellation: true,
		checkpoint: func(_ context.Context, id string, options sandbox.PodCheckpointOptions) error {
			gotID = id
			gotOptions = options
			return nil
		},
	}
	cri, _ := newRestoreTransactionTestService(t)
	t.Cleanup(cri.stopPodOperationRecovery)
	sandboxService := &checkpointSandboxService{controller: controller}
	cri.sandboxService = sandboxService

	sandboxConfig := &runtime.PodSandboxConfig{
		Metadata: &runtime.PodSandboxMetadata{Name: "pod", Namespace: "default", Uid: "uid"},
		Linux:    &runtime.LinuxPodSandboxConfig{CgroupParent: "/pod"},
	}
	sb := sandboxstore.NewSandbox(
		sandboxstore.Metadata{ID: "sandbox-1", Config: sandboxConfig},
		sandboxstore.Status{State: sandboxstore.StateReady},
	)
	sb.Sandboxer = "custom-controller"
	require.NoError(t, cri.sandboxStore.Add(sb))
	_, err := cri.client.SandboxStore().Create(namespaces.WithNamespace(t.Context(), "k8s.io"), sandbox.Sandbox{ID: sb.ID, Runtime: sandbox.RuntimeOpts{Name: "selected.runtime"}})
	require.NoError(t, err)

	containerConfig := &runtime.ContainerConfig{
		Metadata: &runtime.ContainerMetadata{Name: "app"},
		Image:    &runtime.ImageSpec{Image: "example/app:latest"},
	}
	cntr, err := containerstore.NewContainer(
		containerstore.Metadata{
			ID:        "container-1",
			SandboxID: sb.ID,
			Config:    containerConfig,
			ImageRef:  "sha256:image",
		},
		containerstore.WithFakeStatus(containerstore.Status{
			CreatedAt: 1,
			StartedAt: 2,
		}),
	)
	require.NoError(t, err)
	require.NoError(t, cri.containerStore.Add(cntr))

	t.Run("running shim lacks checkpoint support", func(t *testing.T) {
		controller.capabilities = func(_ context.Context, _ sandbox.RuntimeOpts, _, sandboxID string) (sandbox.CheckpointCapabilities, error) {
			require.Equal(t, sb.ID, sandboxID)
			return sandbox.CheckpointCapabilities{}, errdefs.ErrNotImplemented
		}
		defer func() { controller.capabilities = nil }()
		ctx := checkpointAPIContext(t)

		_, err := cri.CheckpointPod(ctx, &runtime.CheckpointPodRequest{PodSandboxId: sb.ID, ContainerIds: []string{cntr.ID}, OutputPath: t.TempDir()})
		require.ErrorIs(t, err, errdefs.ErrNotImplemented)
		manager, err := cri.podOperationManager(ctx)
		require.NoError(t, err)
		require.False(t, manager.HasResource(sb.ID))
		require.Empty(t, gotID)
	})

	for _, outputPath := range []string{"", ".", "checkpoint", "../checkpoint"} {
		t.Run(fmt.Sprintf("invalid output path %q", outputPath), func(t *testing.T) {
			_, err := cri.CheckpointPod(checkpointAPIContext(t), &runtime.CheckpointPodRequest{
				PodSandboxId: sb.ID,
				OutputPath:   outputPath,
				ContainerIds: []string{cntr.ID},
			})
			require.ErrorIs(t, err, errdefs.ErrInvalidArgument)
			assert.Empty(t, gotID, "reject invalid paths before controller dispatch")
		})
	}

	outputPath := filepath.Join(t.TempDir(), "controller-owned", "output")
	_, err = cri.CheckpointPod(checkpointAPIContext(t), &runtime.CheckpointPodRequest{
		PodSandboxId: sb.ID,
		OutputPath:   outputPath,
		ContainerIds: []string{cntr.ID},
		Options:      map[string]string{"controller-specific": "value"},
	})
	require.NoError(t, err)
	assert.Equal(t, sb.ID, gotID)
	assert.Equal(t, "custom-controller", sandboxService.sandboxer)
	assert.Equal(t, outputPath, gotOptions.OutputPath)
	assert.Equal(t, map[string]string{"controller-specific": "value"}, gotOptions.Options)

	decodedSandbox := new(runtime.PodSandboxConfig)
	require.NoError(t, typeurl.UnmarshalTo(gotOptions.SandboxConfig, decodedSandbox))
	assert.True(t, proto.Equal(sandboxConfig, decodedSandbox))
	require.Len(t, gotOptions.Containers, 1)
	assert.Equal(t, cntr.ID, gotOptions.Containers[0].ID)
	assert.Equal(t, "app", gotOptions.Containers[0].Name)

	decodedConfig := new(runtime.ContainerConfig)
	require.NoError(t, typeurl.UnmarshalTo(gotOptions.Containers[0].Config, decodedConfig))
	assert.True(t, proto.Equal(containerConfig, decodedConfig))
	decodedStatus := new(runtime.ContainerStatus)
	require.NoError(t, typeurl.UnmarshalTo(gotOptions.Containers[0].Status, decodedStatus))
	assert.Equal(t, runtime.ContainerState_CONTAINER_RUNNING, decodedStatus.State)
	assert.Equal(t, "sha256:image", decodedStatus.ImageRef)
}

func TestCheckpointPodDoesNotInterpretControllerOptions(t *testing.T) {
	controllerErr := errdefs.ErrInvalidArgument
	controller := &checkpointControllerStub{
		supportsCancellation: true,
		checkpoint: func(_ context.Context, _ string, options sandbox.PodCheckpointOptions) error {
			assert.Equal(t, map[string]string{"unknown-to-cri": "value"}, options.Options)
			return controllerErr
		},
	}
	cri, _ := newRestoreTransactionTestService(t)
	t.Cleanup(cri.stopPodOperationRecovery)
	cri.sandboxService = &checkpointSandboxService{controller: controller}
	sb := sandboxstore.NewSandbox(
		sandboxstore.Metadata{
			ID:     "sandbox-1",
			Config: &runtime.PodSandboxConfig{},
		},
		sandboxstore.Status{State: sandboxstore.StateReady},
	)
	sb.Sandboxer = "custom"
	require.NoError(t, cri.sandboxStore.Add(sb))
	_, err := cri.client.SandboxStore().Create(namespaces.WithNamespace(t.Context(), "k8s.io"), sandbox.Sandbox{ID: sb.ID, Runtime: sandbox.RuntimeOpts{Name: "selected.runtime"}})
	require.NoError(t, err)

	cntr, err := containerstore.NewContainer(
		containerstore.Metadata{
			ID:        "container-1",
			SandboxID: sb.ID,
			Config: &runtime.ContainerConfig{
				Metadata: &runtime.ContainerMetadata{Name: "app"},
			},
		},
		containerstore.WithFakeStatus(containerstore.Status{CreatedAt: 1, StartedAt: 2}),
	)
	require.NoError(t, err)
	require.NoError(t, cri.containerStore.Add(cntr))

	_, err = cri.CheckpointPod(checkpointAPIContext(t), &runtime.CheckpointPodRequest{PodSandboxId: sb.ID,
		OutputPath:   filepath.Join(t.TempDir(), "opaque"),
		ContainerIds: []string{cntr.ID},
		Options:      map[string]string{"unknown-to-cri": "value"},
	})
	require.ErrorIs(t, err, controllerErr)
}

func TestCheckpointPodRejectsInvalidContainerSelection(t *testing.T) {
	for _, test := range []struct {
		name      string
		ids       []string
		sandboxID string
		status    containerstore.Status
		expected  error
	}{
		{name: "missing selection", expected: errdefs.ErrInvalidArgument},
		{name: "empty selection", ids: []string{}, expected: errdefs.ErrInvalidArgument},
		{name: "empty ID", ids: []string{""}, expected: errdefs.ErrInvalidArgument},
		{name: "different Pod", ids: []string{"container-1"}, sandboxID: "other-sandbox", expected: errdefs.ErrInvalidArgument},
		{name: "created container", ids: []string{"container-1"}, sandboxID: "sandbox-1", status: containerstore.Status{CreatedAt: 1}, expected: errdefs.ErrFailedPrecondition},
		{name: "exited container", ids: []string{"container-1"}, sandboxID: "sandbox-1", status: containerstore.Status{CreatedAt: 1, StartedAt: 2, FinishedAt: 3}, expected: errdefs.ErrFailedPrecondition},
		{name: "duplicate ID", ids: []string{"container-1", "container-1"}, sandboxID: "sandbox-1", status: containerstore.Status{CreatedAt: 1, StartedAt: 2}, expected: errdefs.ErrInvalidArgument},
		{name: "duplicate abbreviated ID", ids: []string{"container-1", "container-"}, sandboxID: "sandbox-1", status: containerstore.Status{CreatedAt: 1, StartedAt: 2}, expected: errdefs.ErrInvalidArgument},
	} {
		t.Run(test.name, func(t *testing.T) {
			cri := newTestCRIService()
			cri.config.RootDir = t.TempDir()
			t.Cleanup(cri.stopPodOperationRecovery)
			called := false
			cri.sandboxService = &checkpointSandboxService{controller: &checkpointControllerStub{
				supportsCancellation: true, checkpoint: func(context.Context, string, sandbox.PodCheckpointOptions) error {
					called = true
					return nil
				},
			}}
			sb := sandboxstore.NewSandbox(
				sandboxstore.Metadata{ID: "sandbox-1", Config: &runtime.PodSandboxConfig{}},
				sandboxstore.Status{State: sandboxstore.StateReady},
			)
			sb.Sandboxer = "custom"
			require.NoError(t, cri.sandboxStore.Add(sb))
			cntr, err := containerstore.NewContainer(containerstore.Metadata{
				ID:        "container-1",
				SandboxID: test.sandboxID,
				Config:    &runtime.ContainerConfig{Metadata: &runtime.ContainerMetadata{Name: "app"}},
			}, containerstore.WithFakeStatus(test.status))
			require.NoError(t, err)
			require.NoError(t, cri.containerStore.Add(cntr))

			_, err = cri.CheckpointPod(checkpointAPIContext(t), &runtime.CheckpointPodRequest{PodSandboxId: sb.ID,
				OutputPath:   t.TempDir(),
				ContainerIds: test.ids,
			})
			require.ErrorIs(t, err, test.expected)
			assert.False(t, called, "invalid selections must not reach the controller")
		})
	}
}

func TestRestorePodRejectsRelativeCheckpointPath(t *testing.T) {
	for _, path := range []string{"", ".", "checkpoint", "../checkpoint"} {
		t.Run(fmt.Sprintf("invalid checkpoint path %q", path), func(t *testing.T) {
			cri := newTestCRIService()
			cri.config.RootDir = t.TempDir()
			t.Cleanup(cri.stopPodOperationRecovery)
			request := restoreTransactionRequest(t)
			request.CheckpointPath = path
			_, err := cri.RestorePod(checkpointAPIContext(t), request)
			require.ErrorIs(t, err, errdefs.ErrInvalidArgument)
		})
	}
}

func TestPodCheckpointValidationErrorCodes(t *testing.T) {
	cri := newTestCRIService()
	cri.config.RootDir = t.TempDir()
	t.Cleanup(cri.stopPodOperationRecovery)

	_, err := cri.CheckpointPod(checkpointAPIContext(t), nil)
	require.ErrorIs(t, err, errdefs.ErrInvalidArgument)
	_, err = cri.CheckpointPod(checkpointAPIContext(t), &runtime.CheckpointPodRequest{})
	require.ErrorIs(t, err, errdefs.ErrInvalidArgument)
	_, err = cri.RestorePod(checkpointAPIContext(t), nil)
	require.ErrorIs(t, err, errdefs.ErrInvalidArgument)
	_, err = cri.RestorePod(checkpointAPIContext(t), &runtime.RestorePodRequest{})
	require.ErrorIs(t, err, errdefs.ErrInvalidArgument)
}

func TestRestorePodSelectsCustomControllerWithoutCRIU(t *testing.T) {
	cri := newTestCRIService()
	cri.config.RootDir = t.TempDir()
	t.Cleanup(cri.stopPodOperationRecovery)
	cri.config.Runtimes = map[string]criconfig.Runtime{
		"vm-runtime": {Sandboxer: "custom-controller"},
	}
	controllerErr := errors.New("selected custom controller")
	service := &checkpointSandboxService{err: controllerErr}
	cri.sandboxService = service

	_, err := cri.RestorePod(checkpointAPIContext(t), restoreTransactionRequest(t))
	require.ErrorIs(t, err, controllerErr)
	assert.Equal(t, "custom-controller", service.sandboxer)
}

func TestPodCheckpointAPIsDisabledByConfiguration(t *testing.T) {
	cri := newTestCRIService()
	cri.config.RootDir = t.TempDir()
	t.Cleanup(cri.stopPodOperationRecovery)
	enabled := false
	cri.config.EnableCheckpointRestore = &enabled
	cri.shimPath = t.TempDir()

	_, err := cri.CheckpointPod(checkpointAPIContext(t), &runtime.CheckpointPodRequest{PodSandboxId: "sandbox"})
	require.ErrorContains(t, err, "checkpoint/restore support is disabled by configuration")
	require.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
	_, err = cri.RestorePod(checkpointAPIContext(t), restoreTransactionRequest(t))
	require.ErrorContains(t, err, "checkpoint/restore support is disabled by configuration")
}

func TestRestorePodResourcesRetainsTasksWhenPreparationFails(t *testing.T) {
	for _, failAt := range []int{1, 2} {
		t.Run(fmt.Sprintf("member %d", failAt), func(t *testing.T) {
			request := restoreTransactionRequest(t)
			options, err := restoreOptionsFromCRI(request)
			require.NoError(t, err)
			operations := &restoreOperationsStub{containerIDs: []string{"new-app", "new-sidecar"}, prepareErrAt: failAt}
			controller := &checkpointControllerStub{restore: func(context.Context, string, sandbox.PodRestoreOptions) (sandbox.PodRestoreResult, error) {
				return sandbox.PodRestoreResult{RestoredContainers: []sandbox.RestoredContainer{
					{ID: "new-app", Name: "app", TaskCheckpointImage: "prepared-app"},
					{ID: "new-sidecar", Name: "sidecar", TaskCheckpointImage: "prepared-sidecar"},
				}}, nil
			}}
			owner, err := podoperation.New(t.TempDir(), "boot")
			require.NoError(t, err)
			_, err = owner.Run(t.Context(), 2, "restore", "request", func(ctx context.Context) ([]byte, error) {
				response, err := restorePodResources(ctx, request, options, controller, operations, false)
				require.Nil(t, response)
				return nil, err
			})
			require.ErrorContains(t, err, "task preparation failed")
			require.Equal(t, failAt, operations.prepareCalls)
			require.Empty(t, operations.deleted, "the cancellation owner must join admitted native work before deleting images")
			require.NotContains(t, operations.calls, "remove:new-sandbox")
			require.NotContains(t, operations.calls, "commit:new-sandbox")
			require.ErrorIs(t, owner.Attach(t.Context(), 2, "restore", func(context.Context) error {
				t.Fatal("an incomplete restore admitted a start")
				return nil
			}), podoperation.ErrUncertain)
		})
	}
}
