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
	apitypes "github.com/containerd/containerd/api/types"
	"path/filepath"
	"testing"
	"time"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/sandbox"
	imagestore "github.com/containerd/containerd/v2/internal/cri/store/image"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/errdefs"
	"github.com/containerd/typeurl/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
)

type checkpointControllerStub struct {
	sandbox.Controller
	checkpoint           func(context.Context, string, sandbox.PodCheckpointOptions) error
	restore              func(context.Context, string, sandbox.PodRestoreOptions) (sandbox.PodRestoreResult, error)
	supportsCancellation bool
	capabilities         func(context.Context, sandbox.RuntimeOpts, string, string) (sandbox.CheckpointCapabilities, error)
	cancelRestore        func(context.Context, string, string) error
	cancelCheckpoint     func(context.Context, string, string) error
}

func (c *checkpointControllerStub) CheckpointPod(ctx context.Context, sandboxID string, opts sandbox.PodCheckpointOptions) error {
	return c.checkpoint(ctx, sandboxID, opts)
}

func (c *checkpointControllerStub) PrepareRestoreContainers(ctx context.Context, sandboxID string, opts sandbox.PodRestoreOptions) (sandbox.PodRestoreResult, error) {
	return c.restore(ctx, sandboxID, opts)
}

type checkpointSandboxService struct {
	sandboxService
	controller sandbox.Controller
	sandboxer  string
	err        error
}

func (s *checkpointSandboxService) SandboxController(sandboxer string) (sandbox.Controller, error) {
	s.sandboxer = sandboxer
	return s.controller, s.err
}

func checkpointAPIContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(namespaces.WithNamespace(context.Background(), "k8s.io"), time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestRestoreOptionsFromCRIContainsOnlyData(t *testing.T) {
	request := &runtime.RestorePodRequest{
		CheckpointPath: filepath.Join(t.TempDir(), "checkpoint"),
		RuntimeHandler: "vm-runtime",
		Options:        map[string]string{"controller-specific": "value"},
		Config: &runtime.PodSandboxConfig{
			Metadata: &runtime.PodSandboxMetadata{Name: "pod", Namespace: "default", Uid: "new-uid"},
		},
		ContainerConfigs: []*runtime.ContainerConfig{{
			Metadata: &runtime.ContainerMetadata{Name: "app"},
			Image:    &runtime.ImageSpec{Image: "example/app:latest"},
		}},
	}
	options, err := restoreOptionsFromCRI(request)
	require.NoError(t, err)
	assert.Equal(t, request.CheckpointPath, options.CheckpointPath)
	assert.Equal(t, request.Options, options.Options)
	require.Len(t, options.Containers, 1)
	assert.Empty(t, options.Containers[0].ID)
	assert.Equal(t, "app", options.Containers[0].Name)

	sandboxConfig := new(runtime.PodSandboxConfig)
	require.NoError(t, typeurl.UnmarshalTo(options.SandboxConfig, sandboxConfig))
	assert.True(t, proto.Equal(request.Config, sandboxConfig))
	containerConfig := new(runtime.ContainerConfig)
	require.NoError(t, typeurl.UnmarshalTo(options.Containers[0].Config, containerConfig))
	assert.True(t, proto.Equal(request.ContainerConfigs[0], containerConfig))
}

func TestDeleteTaskCheckpoint(t *testing.T) {
	const image = "localhost/checkpoint:prepared"
	for _, test := range []struct {
		name string
		err  error
	}{
		{name: "success"},
		{name: "deletion fails", err: errdefs.ErrUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := &removeCheckpointImageStore{delete: func(name string) error {
				assert.Equal(t, image, name)
				return test.err
			}}
			cri := newTestCRIService()
			client, err := containerd.New("", containerd.WithServices(containerd.WithImageStore(store)))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, client.Close()) })
			cri.client = client

			require.ErrorIs(t, cri.deleteTaskCheckpoint(t.Context(), image), test.err)
			require.Len(t, store.deleteOptions, 1)
			assert.True(t, store.deleteOptions[0].Synchronous)
		})
	}
}

func TestValidateRestoreResult(t *testing.T) {
	requested := []sandbox.PodRestoreContainer{
		{ID: "one", Name: "app"},
		{ID: "two", Name: "sidecar"},
	}
	prepared, err := validateRestoreResult(requested, sandbox.PodRestoreResult{
		RestoredContainers: []sandbox.RestoredContainer{
			{ID: "two", Name: "sidecar"},
			{ID: "one", Name: "app", TaskCheckpointImage: "localhost/checkpoint:app"},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{
		"app":     "localhost/checkpoint:app",
		"sidecar": "",
	}, prepared)

	for _, test := range []struct {
		name       string
		containers []sandbox.RestoredContainer
		wantErr    string
	}{
		{
			name:       "missing container",
			containers: []sandbox.RestoredContainer{{ID: "one", Name: "app"}},
			wantErr:    "prepared 1 containers, expected 2",
		},
		{
			name: "empty name",
			containers: []sandbox.RestoredContainer{
				{ID: "one"},
				{ID: "two", Name: "sidecar"},
			},
			wantErr: "has no container name",
		},
		{
			name: "duplicate name",
			containers: []sandbox.RestoredContainer{
				{ID: "one", Name: "app"},
				{ID: "one", Name: "app"},
			},
			wantErr: "more than once",
		},
		{
			name: "unexpected name",
			containers: []sandbox.RestoredContainer{
				{ID: "one", Name: "app"},
				{ID: "two", Name: "unexpected"},
			},
			wantErr: "unexpected container",
		},
		{
			name: "empty ID",
			containers: []sandbox.RestoredContainer{
				{Name: "app"},
				{ID: "two", Name: "sidecar"},
			},
			wantErr: "has no container ID",
		},
		{
			name: "incorrect ID",
			containers: []sandbox.RestoredContainer{
				{ID: "other", Name: "app"},
				{ID: "two", Name: "sidecar"},
			},
			wantErr: `with ID "other", expected "one"`,
		},
		{
			name: "duplicate ID",
			containers: []sandbox.RestoredContainer{
				{ID: "one", Name: "app"},
				{ID: "one", Name: "sidecar"},
			},
			wantErr: `with ID "one", expected "two"`,
		},
		{
			name: "swapped IDs",
			containers: []sandbox.RestoredContainer{
				{ID: "two", Name: "app"},
				{ID: "one", Name: "sidecar"},
			},
			wantErr: `with ID "two", expected "one"`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			prepared, err := validateRestoreResult(requested, sandbox.PodRestoreResult{RestoredContainers: test.containers})
			require.ErrorContains(t, err, test.wantErr)
			assert.Nil(t, prepared)
		})
	}
}

type restoreOperationsStub struct {
	logPaths      map[string]string
	logOwnerPaths map[string]string
	logErr        error
	onPrepare     func(string) error
	calls         []string
	containerIDs  []string
	prepared      []sandbox.PodRestoreContainer
	createCalls   int
	createErrAt   int
	prepareCalls  int
	prepareErrAt  int
	imageRefs     map[string]string
	saveErr       error
	commitErr     error
	saved         map[string]string
	deleted       []string
}

func (o *restoreOperationsStub) runPodSandboxForRestore(_ context.Context, request *runtime.RunPodSandboxRequest, _ *nativePodRestore, prepare ...sandbox.PrepareRestoreOptions) (*runtime.RunPodSandboxResponse, error) {
	o.calls = append(o.calls, "run:"+request.GetRuntimeHandler())
	if len(prepare) != 0 {
		o.prepared = append([]sandbox.PodRestoreContainer(nil), prepare[0].Containers...)
	}
	return &runtime.RunPodSandboxResponse{PodSandboxId: "new-sandbox"}, nil
}

func (o *restoreOperationsStub) commitPodRestore(_ context.Context, id string) error {
	o.calls = append(o.calls, "commit:"+id)
	return o.commitErr
}

func (o *restoreOperationsStub) createContainerForRestore(_ context.Context, request *runtime.CreateContainerRequest, _ string) (*runtime.CreateContainerResponse, error) {
	o.createCalls++
	name := request.GetConfig().GetMetadata().GetName()
	o.calls = append(o.calls, "create:"+name)
	if o.createErrAt == o.createCalls {
		return nil, errors.New("create failed")
	}
	return &runtime.CreateContainerResponse{ContainerId: o.containerIDs[o.createCalls-1]}, nil
}

func (o *restoreOperationsStub) RemovePodSandbox(_ context.Context, request *runtime.RemovePodSandboxRequest) (*runtime.RemovePodSandboxResponse, error) {
	o.calls = append(o.calls, "remove:"+request.GetPodSandboxId())
	return &runtime.RemovePodSandboxResponse{}, nil
}

func (o *restoreOperationsStub) saveContainerTaskCheckpoint(containerID, image string) error {
	o.calls = append(o.calls, "save:"+containerID)
	if o.saveErr != nil {
		return o.saveErr
	}
	if o.saved == nil {
		o.saved = make(map[string]string)
	}
	o.saved[containerID] = image
	return nil
}

func (o *restoreOperationsStub) containerImageRefForRestore(containerID string) (string, error) {
	if o.imageRefs != nil {
		return o.imageRefs[containerID], nil
	}
	return "sha256:" + containerID, nil
}

func (o *restoreOperationsStub) containerLogPathsForRestore(containerID string) (string, string, error) {
	o.calls = append(o.calls, "log:"+containerID)
	return o.logPaths[containerID], o.logOwnerPaths[containerID], o.logErr
}

func (o *restoreOperationsStub) prepareContainerTaskForRestore(_ context.Context, containerID string) error {
	o.prepareCalls++
	o.calls = append(o.calls, "task:"+containerID)
	if o.prepareErrAt == o.prepareCalls {
		return errors.New("task preparation failed")
	}
	if o.onPrepare != nil {
		return o.onPrepare(containerID)
	}
	return nil
}

func (o *restoreOperationsStub) deleteTaskCheckpoint(_ context.Context, image string) error {
	o.calls = append(o.calls, "delete:"+image)
	o.deleted = append(o.deleted, image)
	return nil
}

func TestRestorePodResourcesKeepsSequencingInCRI(t *testing.T) {
	request := restoreTransactionRequest(t)
	options, err := restoreOptionsFromCRI(request)
	require.NoError(t, err)
	options.Containers[0].ImageRef = "sha256:new-app"
	options.Containers[1].ImageRef = "sha256:new-sidecar"
	operations := &restoreOperationsStub{containerIDs: []string{"new-app", "new-sidecar"}}
	controller := &checkpointControllerStub{
		restore: func(_ context.Context, sandboxID string, options sandbox.PodRestoreOptions) (sandbox.PodRestoreResult, error) {
			operations.calls = append(operations.calls, "controller:"+sandboxID)
			assert.Equal(t, "new-app", options.Containers[0].ID)
			assert.Equal(t, "new-sidecar", options.Containers[1].ID)
			assert.Equal(t, "sha256:new-app", options.Containers[0].ImageRef)
			config := new(runtime.ContainerConfig)
			require.NoError(t, typeurl.UnmarshalTo(options.Containers[0].Config, config))
			assert.Equal(t, "example/app:latest", config.GetImage().GetImage())
			return sandbox.PodRestoreResult{
				RestoredContainers: []sandbox.RestoredContainer{
					{ID: "new-app", Name: "app", TaskCheckpointImage: "localhost/checkpoint:app"},
					{ID: "new-sidecar", Name: "sidecar"},
				},
			}, nil
		},
	}

	response, err := restorePodResources(context.Background(), request, options, controller, operations, false, nil)
	require.NoError(t, err)
	assert.Equal(t, "new-sandbox", response.GetPodSandboxId())
	require.Len(t, operations.prepared, 2)
	assert.Equal(t, "sha256:new-app", operations.prepared[0].ImageRef)
	assert.Equal(t, "sha256:new-sidecar", operations.prepared[1].ImageRef)
	assert.Empty(t, operations.prepared[0].ID)
	assert.Empty(t, operations.prepared[1].ID)
	require.Len(t, response.GetRestoredContainers(), 2)
	assert.Equal(t, "new-app", response.GetRestoredContainers()[0].GetContainerId())
	assert.Equal(t, map[string]string{"new-app": "localhost/checkpoint:app", "new-sidecar": ""}, operations.saved)
	assert.Equal(t, []string{
		"run:vm-runtime",
		"create:app",
		"create:sidecar",
		"controller:new-sandbox",
		"save:new-app",
		"save:new-sidecar",
		"task:new-app",
		"task:new-sidecar",
		"commit:new-sandbox",
	}, operations.calls)
}

func TestRestorePodResourcesRejectsChangedImageIdentity(t *testing.T) {
	request := restoreTransactionRequest(t)
	options, err := restoreOptionsFromCRI(request)
	require.NoError(t, err)
	options.Containers[0].ImageRef = "sha256:prepared-app"
	operations := &restoreOperationsStub{containerIDs: []string{"new-app", "new-sidecar"}}
	controller := &checkpointControllerStub{restore: func(context.Context, string, sandbox.PodRestoreOptions) (sandbox.PodRestoreResult, error) {
		t.Fatal("restore accepted an image different from the prepared sandbox")
		return sandbox.PodRestoreResult{}, nil
	}}
	response, err := restorePodResources(t.Context(), request, options, controller, operations, false, nil)
	require.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
	require.ErrorContains(t, err, "image identity changed")
	assert.Nil(t, response)
	assert.Equal(t, []string{"run:vm-runtime", "create:app", "remove:new-sandbox"}, operations.calls)
}

func TestRestorePodResourcesRollsBackRejectedOptions(t *testing.T) {
	request := restoreTransactionRequest(t)
	request.Options = map[string]string{"unsupported-option": "value"}
	options, err := restoreOptionsFromCRI(request)
	require.NoError(t, err)
	operations := &restoreOperationsStub{containerIDs: []string{"new-app", "new-sidecar"}}
	controller := &checkpointControllerStub{
		restore: func(_ context.Context, sandboxID string, opts sandbox.PodRestoreOptions) (sandbox.PodRestoreResult, error) {
			operations.calls = append(operations.calls, "controller:"+sandboxID)
			require.Equal(t, request.Options, opts.Options)
			return sandbox.PodRestoreResult{}, fmt.Errorf("unsupported restore options: %w", errdefs.ErrInvalidArgument)
		},
	}

	response, err := restorePodResources(checkpointAPIContext(t), request, options, controller, operations, false, nil)
	require.ErrorIs(t, err, errdefs.ErrInvalidArgument)
	assert.Nil(t, response)
	assert.Empty(t, operations.saved)
	assert.Equal(t, []string{
		"run:vm-runtime",
		"create:app",
		"create:sidecar",
		"controller:new-sandbox",
		"remove:new-sandbox",
	}, operations.calls)
}

func TestRestorePodResourcesRollsBackControllerArtifacts(t *testing.T) {
	request := restoreTransactionRequest(t)
	request.ContainerConfigs = request.ContainerConfigs[:1]
	options, err := restoreOptionsFromCRI(request)
	require.NoError(t, err)
	operations := &restoreOperationsStub{containerIDs: []string{"new-app"}}
	controller := &checkpointControllerStub{
		restore: func(_ context.Context, _ string, _ sandbox.PodRestoreOptions) (sandbox.PodRestoreResult, error) {
			return sandbox.PodRestoreResult{
				RestoredContainers: []sandbox.RestoredContainer{{
					Name:                "unexpected",
					TaskCheckpointImage: "localhost/checkpoint:prepared",
				}},
			}, nil
		},
	}

	_, err = restorePodResources(context.Background(), request, options, controller, operations, false, nil)
	require.ErrorContains(t, err, "unexpected container")
	assert.Equal(t, []string{
		"run:vm-runtime",
		"create:app",
		"delete:localhost/checkpoint:prepared",
		"remove:new-sandbox",
	}, operations.calls)
}

func TestRestorePodResourcesRollsBackMismatchedContainerIDs(t *testing.T) {
	for _, test := range []struct {
		name string
		ids  []string
	}{
		{name: "empty ID", ids: []string{"", "new-sidecar"}},
		{name: "incorrect ID", ids: []string{"other", "new-sidecar"}},
		{name: "duplicate ID", ids: []string{"new-app", "new-app"}},
		{name: "swapped IDs", ids: []string{"new-sidecar", "new-app"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := restoreTransactionRequest(t)
			options, err := restoreOptionsFromCRI(request)
			require.NoError(t, err)
			operations := &restoreOperationsStub{containerIDs: []string{"new-app", "new-sidecar"}}
			controller := &checkpointControllerStub{
				restore: func(_ context.Context, _ string, _ sandbox.PodRestoreOptions) (sandbox.PodRestoreResult, error) {
					return sandbox.PodRestoreResult{
						RestoredContainers: []sandbox.RestoredContainer{
							{ID: test.ids[0], Name: "app", TaskCheckpointImage: "localhost/checkpoint:app"},
							{ID: test.ids[1], Name: "sidecar", TaskCheckpointImage: "localhost/checkpoint:sidecar"},
						},
					}, nil
				},
			}

			response, err := restorePodResources(context.Background(), request, options, controller, operations, false, nil)
			require.ErrorContains(t, err, "sandbox controller")
			assert.Nil(t, response)
			assert.Empty(t, operations.saved)
			assert.Equal(t, []string{
				"run:vm-runtime",
				"create:app",
				"create:sidecar",
				"delete:localhost/checkpoint:app",
				"delete:localhost/checkpoint:sidecar",
				"remove:new-sandbox",
			}, operations.calls)
		})
	}
}

func TestRestorePodResourcesCleansTransferredTaskCheckpoint(t *testing.T) {
	request := restoreTransactionRequest(t)
	request.ContainerConfigs = request.ContainerConfigs[:1]
	options, err := restoreOptionsFromCRI(request)
	require.NoError(t, err)
	operations := &restoreOperationsStub{
		containerIDs: []string{"new-app"},
		saveErr:      errors.New("save failed"),
	}
	controller := &checkpointControllerStub{
		restore: func(_ context.Context, _ string, _ sandbox.PodRestoreOptions) (sandbox.PodRestoreResult, error) {
			return sandbox.PodRestoreResult{
				RestoredContainers: []sandbox.RestoredContainer{{
					ID:                  "new-app",
					Name:                "app",
					TaskCheckpointImage: "localhost/checkpoint:prepared",
				}},
			}, nil
		},
	}

	_, err = restorePodResources(context.Background(), request, options, controller, operations, false, nil)
	require.ErrorContains(t, err, "save failed")
	assert.Equal(t, []string{
		"run:vm-runtime",
		"create:app",
		"save:new-app",
		"delete:localhost/checkpoint:prepared",
		"remove:new-sandbox",
	}, operations.calls)
}

func TestRestorePodResourcesRollsBackCreateFailure(t *testing.T) {
	request := restoreTransactionRequest(t)
	options, err := restoreOptionsFromCRI(request)
	require.NoError(t, err)
	operations := &restoreOperationsStub{
		containerIDs: []string{"new-app", "new-sidecar"},
		createErrAt:  2,
	}
	controller := &checkpointControllerStub{
		restore: func(context.Context, string, sandbox.PodRestoreOptions) (sandbox.PodRestoreResult, error) {
			return sandbox.PodRestoreResult{}, fmt.Errorf("controller must not be called")
		},
	}

	_, err = restorePodResources(context.Background(), request, options, controller, operations, false, nil)
	require.ErrorContains(t, err, "create failed")
	assert.Equal(t, []string{
		"run:vm-runtime",
		"create:app",
		"create:sidecar",
		"remove:new-sandbox",
	}, operations.calls)
}

func restoreTransactionRequest(t *testing.T) *runtime.RestorePodRequest {
	return &runtime.RestorePodRequest{
		CheckpointPath: filepath.Join(t.TempDir(), "checkpoint"),
		RuntimeHandler: "vm-runtime",
		Config: &runtime.PodSandboxConfig{
			Metadata: &runtime.PodSandboxMetadata{Name: "pod", Namespace: "default", Uid: "new-uid"},
		},
		ContainerConfigs: []*runtime.ContainerConfig{
			{
				Metadata: &runtime.ContainerMetadata{Name: "app"},
				Image:    &runtime.ImageSpec{Image: "example/app:latest"},
			},
			{
				Metadata: &runtime.ContainerMetadata{Name: "sidecar"},
				Image:    &runtime.ImageSpec{Image: "example/sidecar:latest"},
			},
		},
	}
}

func TestPodCheckpointRequestsRequireDeadline(t *testing.T) {
	err := requirePodCheckpointDeadline(context.Background(), "pod checkpoint")
	require.ErrorContains(t, err, "finite context deadline")
	require.ErrorIs(t, err, errdefs.ErrInvalidArgument)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ctx, deadlineCancel := context.WithTimeout(ctx, time.Second)
	defer deadlineCancel()
	require.ErrorIs(t, requirePodCheckpointDeadline(ctx, "pod checkpoint"), context.Canceled)
}

func TestCheckpointControllerCapability(t *testing.T) {
	cri := newTestCRIService()
	service := &checkpointSandboxService{controller: &fakeSandboxController{}}
	cri.sandboxService = service

	_, err := cri.checkpointController("vm-runtime", "restore")
	require.ErrorIs(t, err, errdefs.ErrNotImplemented)
	assert.Equal(t, "vm-runtime", service.sandboxer)
}

func TestReserveContainerCheckpoints(t *testing.T) {
	cri := newTestCRIService()
	release, err := cri.reserveContainerCheckpoints([]string{"container-a", "container-b"})
	require.NoError(t, err)

	_, err = cri.reserveContainerCheckpoints([]string{"container-b"})
	require.ErrorContains(t, err, "already in progress")

	release()
	releaseAgain, err := cri.reserveContainerCheckpoints([]string{"container-b"})
	require.NoError(t, err)
	releaseAgain()
}

type restoreImageService struct {
	fakeImageService
	present    map[string]bool
	identities map[string]string
	err        error
}

func (s *restoreImageService) LocalResolve(ref string) (imagestore.Image, error) {
	if s.err != nil {
		return imagestore.Image{}, s.err
	}
	if !s.present[ref] {
		return imagestore.Image{}, errdefs.ErrNotFound
	}
	if s.identities != nil {
		return imagestore.Image{ID: s.identities[ref]}, nil
	}
	return imagestore.Image{ID: ref}, nil
}

func TestResolveRestoreImages(t *testing.T) {
	request := &runtime.RestorePodRequest{ContainerConfigs: []*runtime.ContainerConfig{
		{Image: &runtime.ImageSpec{Image: "registry.example/app:1"}},
		{Image: &runtime.ImageSpec{Image: "registry.example/sidecar:1"}},
	}}
	for _, test := range []struct {
		name    string
		images  *restoreImageService
		wantErr error
	}{
		{name: "all present", images: &restoreImageService{present: map[string]bool{
			"registry.example/app:1": true, "registry.example/sidecar:1": true,
		}, identities: map[string]string{"registry.example/app:1": "sha256:app", "registry.example/sidecar:1": "sha256:sidecar"}}},
		{name: "empty resolved identity", images: &restoreImageService{present: map[string]bool{
			"registry.example/app:1": true, "registry.example/sidecar:1": true,
		}, identities: map[string]string{}}, wantErr: errdefs.ErrFailedPrecondition},
		{name: "missing image is not pulled", images: &restoreImageService{present: map[string]bool{
			"registry.example/app:1": true,
		}}, wantErr: errdefs.ErrFailedPrecondition},
		{name: "lookup failure", images: &restoreImageService{err: errdefs.ErrUnavailable}, wantErr: errdefs.ErrUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			cri := newTestCRIService()
			cri.ImageService = test.images
			containers := make([]sandbox.PodRestoreContainer, len(request.ContainerConfigs))
			err := cri.resolveRestoreImages(request, containers)
			if test.wantErr == nil {
				require.NoError(t, err)
				assert.Equal(t, "sha256:app", containers[0].ImageRef)
				assert.Equal(t, "sha256:sidecar", containers[1].ImageRef)
				return
			}
			require.ErrorIs(t, err, test.wantErr)
		})
	}
}

func TestRestorePodResourcesRollsBackCommitFailure(t *testing.T) {
	request := restoreTransactionRequest(t)
	request.ContainerConfigs = request.ContainerConfigs[:1]
	options, err := restoreOptionsFromCRI(request)
	require.NoError(t, err)
	operations := &restoreOperationsStub{containerIDs: []string{"new-app"}, commitErr: errors.New("injected commit failure")}
	controller := &checkpointControllerStub{
		restore: func(context.Context, string, sandbox.PodRestoreOptions) (sandbox.PodRestoreResult, error) {
			return sandbox.PodRestoreResult{RestoredContainers: []sandbox.RestoredContainer{{ID: "new-app", Name: "app", TaskCheckpointImage: "prepared-image"}}}, nil
		},
	}
	response, err := restorePodResources(t.Context(), request, options, controller, operations, false, nil)
	require.ErrorContains(t, err, "injected commit failure")
	assert.Nil(t, response)
	assert.Equal(t, []string{"run:vm-runtime", "create:app", "save:new-app", "task:new-app", "commit:new-sandbox", "delete:prepared-image", "remove:new-sandbox"}, operations.calls)
}

func (c *checkpointControllerStub) PodOperationCancellationSupported() bool {
	return c.supportsCancellation
}
func (c *checkpointControllerStub) CancelCheckpoint(ctx context.Context, sandboxID, operationID string) error {
	if c.cancelCheckpoint != nil {
		return c.cancelCheckpoint(ctx, sandboxID, operationID)
	}
	return errdefs.ErrNotImplemented
}
func (c *checkpointControllerStub) CancelRestore(ctx context.Context, sandboxID, operationID string) error {
	if c.cancelRestore != nil {
		return c.cancelRestore(ctx, sandboxID, operationID)
	}
	return errdefs.ErrNotImplemented
}

func (c *checkpointControllerStub) CheckpointCapabilities(ctx context.Context, selected sandbox.RuntimeOpts, handler, sandboxID string) (sandbox.CheckpointCapabilities, error) {
	if c.capabilities != nil {
		return c.capabilities(ctx, selected, handler, sandboxID)
	}
	supported := c.supportsCancellation
	return sandbox.CheckpointCapabilities{Checkpoint: supported, Restore: supported, OperationCancellation: supported, PrepareRestore: supported, DeferredStart: supported, CheckpointStorageIsolation: supported}, nil
}

func TestCheckpointCapabilitiesAreSelectedPerHandler(t *testing.T) {
	controller := &checkpointControllerStub{capabilities: func(_ context.Context, selected sandbox.RuntimeOpts, handler, _ string) (sandbox.CheckpointCapabilities, error) {
		require.Equal(t, "selected.runtime", selected.Name)
		if handler != "supported" {
			return sandbox.CheckpointCapabilities{}, nil
		}
		return sandbox.CheckpointCapabilities{Checkpoint: true, Restore: true, OperationCancellation: true, PrepareRestore: true, CheckpointStorageIsolation: true}, nil
	}}
	selected := sandbox.RuntimeOpts{Name: "selected.runtime"}
	require.NoError(t, requireControllerCheckpointCapabilities(t.Context(), controller, selected, "supported", "source"))
	require.ErrorIs(t, requireControllerCheckpointCapabilities(t.Context(), controller, selected, "other-handler", "source"), errdefs.ErrNotImplemented)
	// A backend that can load a VM but cannot gate application execution must
	// still reject restore before destination resources are allocated.
	require.ErrorIs(t, requireControllerCheckpointCapabilities(t.Context(), controller, selected, "supported", ""), errdefs.ErrNotImplemented)
}

func TestRestorePodResourcesRequiresResolvedImageIdentity(t *testing.T) {
	request := restoreTransactionRequest(t)
	options, err := restoreOptionsFromCRI(request)
	require.NoError(t, err)
	operations := &restoreOperationsStub{containerIDs: []string{"new-app", "new-sidecar"}, imageRefs: map[string]string{}}
	controller := &checkpointControllerStub{restore: func(context.Context, string, sandbox.PodRestoreOptions) (sandbox.PodRestoreResult, error) {
		t.Fatal("restore used the mutable image tag instead of a resolved image identity")
		return sandbox.PodRestoreResult{}, nil
	}}
	response, err := restorePodResources(t.Context(), request, options, controller, operations, false, nil)
	require.ErrorContains(t, err, "no resolved image identity")
	require.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
	require.Nil(t, response)
	require.Zero(t, operations.prepareCalls)
	require.Equal(t, []string{"run:vm-runtime", "create:app", "remove:new-sandbox"}, operations.calls)
}

func (c *checkpointControllerStub) QuiesceCheckpoint(context.Context, string, string) error {
	return nil
}
func (c *checkpointControllerStub) QuiesceRestore(context.Context, string, string) error { return nil }

func (c *checkpointControllerStub) Checkpoint(ctx context.Context, id string, opts sandbox.CheckpointOptions) (sandbox.CheckpointResult, error) {
	pod, err := sandbox.PodCheckpointFromOptions(opts)
	if err != nil {
		return sandbox.CheckpointResult{}, err
	}
	return sandbox.CheckpointResult{}, c.CheckpointPod(ctx, id, pod)
}

type nativeRestoreControllerStub struct {
	*checkpointControllerStub
	request sandbox.RestoreOptions
	calls   int
}

func (c *nativeRestoreControllerStub) Restore(_ context.Context, _ string, opts sandbox.RestoreOptions) (sandbox.RestoreResult, error) {
	c.calls++
	c.request = opts
	return sandbox.RestoreResult{}, nil
}

type nativeRestoreOperationsStub struct {
	restoreOperationsStub
	controller *nativeRestoreControllerStub
}

func (o *nativeRestoreOperationsStub) runPodSandboxForRestore(ctx context.Context, request *runtime.RunPodSandboxRequest, native *nativePodRestore, prepare ...sandbox.PrepareRestoreOptions) (*runtime.RunPodSandboxResponse, error) {
	if _, err := native.restore(ctx, o.controller, "new-sandbox", prepare[0]); err != nil {
		return nil, err
	}
	return o.restoreOperationsStub.runPodSandboxForRestore(ctx, request, native, prepare...)
}

func (o *nativeRestoreOperationsStub) createContainerForRestore(ctx context.Context, request *runtime.CreateContainerRequest, id string) (*runtime.CreateContainerResponse, error) {
	o.containerIDs = append(o.containerIDs, id)
	return o.restoreOperationsStub.createContainerForRestore(ctx, request, id)
}

func TestNativePodRestoreUsesReservedContainerIDs(t *testing.T) {
	request := restoreTransactionRequest(t)
	options, err := restoreOptionsFromCRI(request)
	require.NoError(t, err)
	options.OperationID = "restore"
	controller := &nativeRestoreControllerStub{checkpointControllerStub: &checkpointControllerStub{}}
	operations := &nativeRestoreOperationsStub{controller: controller}
	response, err := restorePodResources(checkpointAPIContext(t), request, options, controller, operations, true, nil)
	require.NoError(t, err)
	require.Equal(t, 1, controller.calls)
	require.Equal(t, options.CheckpointPath, controller.request.Path)
	var metadata apitypes.SandboxPrepareRestoreOptions
	require.NoError(t, typeurl.UnmarshalTo(controller.request.Extensions[sandbox.PodRestoreExtension], &metadata))
	require.Equal(t, options.OperationID, metadata.OperationID)
	require.Len(t, metadata.Containers, len(options.Containers))
	require.Len(t, controller.request.Containers, 2)
	require.Len(t, response.RestoredContainers, 2)
	require.NotEqual(t, operations.containerIDs[0], operations.containerIDs[1])
	for i, container := range controller.request.Containers {
		require.NotEmpty(t, container.ID)
		require.Equal(t, container.ID, operations.containerIDs[i])
		require.Equal(t, container.ID, response.RestoredContainers[i].ContainerId)
		require.Equal(t, container.Name, response.RestoredContainers[i].Name)
		require.Equal(t, container.Name, metadata.Containers[i].Name)
	}
	require.Equal(t, 2, operations.prepareCalls)
}
