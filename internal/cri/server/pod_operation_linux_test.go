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
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	tasks "github.com/containerd/containerd/api/services/tasks/v1"
	tasktypes "github.com/containerd/containerd/api/types/task"
	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/core/sandbox"
	criconfig "github.com/containerd/containerd/v2/internal/cri/config"
	criio "github.com/containerd/containerd/v2/internal/cri/io"
	"github.com/containerd/containerd/v2/internal/cri/server/podoperation"
	"github.com/containerd/containerd/v2/internal/cri/server/podsandbox"
	containerstore "github.com/containerd/containerd/v2/internal/cri/store/container"
	imagestore "github.com/containerd/containerd/v2/internal/cri/store/image"
	sandboxstore "github.com/containerd/containerd/v2/internal/cri/store/sandbox"
	"github.com/containerd/containerd/v2/internal/eventq"
	"github.com/containerd/containerd/v2/internal/registrar"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	shimoperation "github.com/containerd/containerd/v2/pkg/shim/podoperation"
	"github.com/containerd/errdefs"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/emptypb"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func TestCancelPodOperationFencesDelayedAdmission(t *testing.T) {
	c := newTestCRIService()
	c.config.RootDir = t.TempDir()
	t.Cleanup(c.stopPodOperationRecovery)
	ctx := checkpointAPIContext(t)
	const id = "checkpoint"
	require.NoError(t, c.cancelPodOperation(ctx, podoperation.Checkpoint, id))
	reopened := newTestCRIService()
	reopened.config.RootDir = c.config.RootDir
	t.Cleanup(reopened.stopPodOperationRecovery)
	m, err := reopened.podOperationManager(ctx)
	require.NoError(t, err)
	_, err = m.Run(ctx, podoperation.Checkpoint, id, "same namespace", func(context.Context) ([]byte, error) { t.Fatal("settled operation ran"); return nil, nil })
	require.ErrorIs(t, err, podoperation.ErrDuplicate)
	require.NoError(t, reopened.cancelPodOperation(ctx, podoperation.Checkpoint, id))
	other := namespaces.WithNamespace(ctx, "other")
	m, err = reopened.podOperationManager(other)
	require.NoError(t, err)
	_, err = m.Run(other, podoperation.Checkpoint, id, "other request", func(context.Context) ([]byte, error) { return nil, nil })
	require.NoError(t, err)
}

func TestCancelPodOperationRejectsInvalidRootsAndDeadlines(t *testing.T) {
	c := newTestCRIService()
	t.Cleanup(c.stopPodOperationRecovery)
	for _, root := range []string{"", "relative"} {
		c.config.RootDir = root
		err := c.cancelPodOperation(checkpointAPIContext(t), podoperation.Checkpoint, "checkpoint")
		require.ErrorContains(t, err, "absolute")
	}
	c.config.RootDir = t.TempDir()
	err := c.cancelPodOperation(context.Background(), podoperation.Checkpoint, "checkpoint")
	require.ErrorContains(t, err, "deadline")
}

func TestCancelFailedRestorePreparationRecordsNoEffects(t *testing.T) {
	c := newTestCRIService()
	c.config.RootDir = t.TempDir()
	t.Cleanup(c.stopPodOperationRecovery)
	enabled := true
	c.config.EnableCheckpointRestore = &enabled
	ctx := checkpointAPIContext(t)
	_, err := c.RestorePod(ctx, &runtime.RestorePodRequest{})
	require.Error(t, err)
	require.Empty(t, c.sandboxStore.List())
	require.Empty(t, c.containerStore.List())
}

func TestCanceledRestoreRejectsStartHoldingContainerMetadata(t *testing.T) {
	c := newTestCRIService()
	c.config.RootDir = t.TempDir()
	t.Cleanup(c.stopPodOperationRecovery)
	m, err := c.podOperationManager(context.Background())
	require.NoError(t, err)
	_, err = m.Run(context.Background(), 2, "restore", "request", func(context.Context) ([]byte, error) { return nil, nil })
	require.NoError(t, err)
	sb := sandboxstore.NewSandbox(sandboxstore.Metadata{ID: "sandbox"}, sandboxstore.Status{State: sandboxstore.StateReady})
	require.NoError(t, c.sandboxStore.Add(sb))
	cntr, err := containerstore.NewContainer(containerstore.Metadata{ID: "container", SandboxID: sb.ID, PodRestoreOperationID: "restore"}, containerstore.WithFakeStatus(containerstore.Status{}))
	require.NoError(t, err)
	require.NoError(t, c.containerStore.Add(cntr))
	// This callback is a manager fixture; no runtime resources were created.
	require.NoError(t, m.Cancel(context.Background(), 2, "restore", func(context.Context, podoperation.Record) error { return nil }))
	_, err = c.StartContainer(context.Background(), &runtime.StartContainerRequest{ContainerId: cntr.ID})
	require.ErrorIs(t, err, podoperation.ErrCanceled)
}

func TestUncertainOperationCannotBeAcknowledgedOrRecovered(t *testing.T) {
	c := newTestCRIService()
	c.config.RootDir = t.TempDir()
	t.Cleanup(c.stopPodOperationRecovery)
	m, err := c.podOperationManager(context.Background())
	require.NoError(t, err)
	_, err = m.Run(context.Background(), 1, "checkpoint", "request", func(ctx context.Context) ([]byte, error) {
		return nil, podoperation.Join(ctx, func(context.Context) error { return errors.New("child transport lost") })
	})
	require.ErrorContains(t, err, "child transport lost")
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err = c.cancelPodOperation(ctx, podoperation.Checkpoint, "checkpoint")
	require.ErrorIs(t, err, podoperation.ErrUncertain)
	require.ErrorIs(t, c.podOperationRecoveryAllowed(ctx, podoperation.Checkpoint, "checkpoint"), podoperation.ErrUncertain)
}

func TestPodOperationsRejectNilRequestsBeforeEffects(t *testing.T) {
	c := newTestCRIService()
	t.Cleanup(c.stopPodOperationRecovery)
	_, err := c.RestorePod(checkpointAPIContext(t), nil)
	require.ErrorIs(t, err, errdefs.ErrInvalidArgument)
	_, err = c.CheckpointPod(checkpointAPIContext(t), nil)
	require.ErrorIs(t, err, errdefs.ErrInvalidArgument)
	require.Empty(t, c.sandboxStore.List())
	require.Empty(t, c.containerStore.List())
}

func TestRestoreRejectsUnsupportedCancellationBeforeEffects(t *testing.T) {
	c := newTestCRIService()
	c.config.RootDir = t.TempDir()
	t.Cleanup(c.stopPodOperationRecovery)
	c.config.Runtimes = map[string]criconfig.Runtime{"vm-runtime": {Sandboxer: "unsupported"}}
	called := false
	c.sandboxService = &checkpointSandboxService{controller: &checkpointControllerStub{restore: func(context.Context, string, sandbox.PodRestoreOptions) (sandbox.PodRestoreResult, error) {
		called = true
		return sandbox.PodRestoreResult{}, nil
	}}}
	_, err := c.RestorePod(checkpointAPIContext(t), restoreTransactionRequest(t))
	require.ErrorIs(t, err, errdefs.ErrNotImplemented)
	require.False(t, called)
	require.Empty(t, c.sandboxStore.List())
	require.Empty(t, c.containerStore.List())
}

func TestInterruptedCallerSchedulesIndependentCleanup(t *testing.T) {
	c := newTestCRIService()
	c.config.RootDir = t.TempDir()
	t.Cleanup(c.stopPodOperationRecovery)
	ctx, cancel := context.WithCancel(checkpointAPIContext(t))
	request := restoreTransactionRequest(t)
	_, err := c.runPodOperation(ctx, podoperation.Restore, "restore-operation", request, func(context.Context) (proto.Message, error) { cancel(); return &runtime.RestorePodResponse{}, nil })
	require.ErrorIs(t, err, context.Canceled)
	manager, err := c.podOperationManager(context.Background())
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		r, err := podoperation.Read(manager.StateDirectory(), 2, "restore-operation")
		return err == nil && r.Settled
	}, time.Second, time.Millisecond)
}

func TestRestoreDuplicateCannotClaimOrCleanAnOrdinarySandbox(t *testing.T) {
	c := newTestCRIService()
	c.config.RootDir = t.TempDir()
	t.Cleanup(c.stopPodOperationRecovery)
	request := restoreTransactionRequest(t)
	const healthy = "ordinary-sandbox"
	name := makeSandboxName(request.Config.Metadata)
	require.NoError(t, c.sandboxNameIndex.Reserve(name, healthy))
	invoked := false
	_, err := c.runPodOperation(checkpointAPIContext(t), podoperation.Restore, "restore-operation", request, func(context.Context) (proto.Message, error) { invoked = true; return nil, nil })
	require.ErrorIs(t, err, errdefs.ErrAlreadyExists)
	require.False(t, invoked)
	assertOwner := func() {
		t.Helper()
		var reserved *registrar.ReservedErr
		require.ErrorAs(t, c.sandboxNameIndex.Reserve(name, "unexpected-owner"), &reserved)
		require.Equal(t, healthy, reserved.Key)
	}
	assertOwner()
	err = c.cancelPodOperation(checkpointAPIContext(t), podoperation.Restore, "restore-operation")
	require.NoError(t, err)
	assertOwner()
}

func TestCancellationReleasesReservationAfterUnloadedCreateFailure(t *testing.T) {
	for _, dispatched := range []bool{false, true} {
		t.Run(fmt.Sprintf("dispatched=%t", dispatched), func(t *testing.T) {
			c, ctx := newRestoreTransactionTestService(t)
			t.Cleanup(c.stopPodOperationRecovery)
			request := restoreTransactionRequest(t)
			target := `["default","pod","new-uid",0]`
			const resource = "reserved-but-not-created"
			require.NoError(t, c.sandboxNameIndex.Reserve(makeSandboxName(request.Config.Metadata), resource))
			c.sandboxService = &checkpointSandboxService{controller: &checkpointControllerStub{supportsCancellation: true, cancelRestore: func(_ context.Context, sandboxID, operationID string) error {
				require.True(t, dispatched, "local failure dispatched native cancellation")
				require.Equal(t, resource, sandboxID)
				require.Equal(t, "restore-operation", operationID)
				return nil
			}}}
			manager, err := c.podOperationManager(ctx)
			require.NoError(t, err)
			createErr := errors.New("sandbox creation failed")
			_, err = manager.RunWithMetadata(ctx, 2, "restore-operation", "request", target, func(owner context.Context) ([]byte, error) {
				require.NoError(t, podoperation.SetReservation(owner, resource))
				require.NoError(t, podoperation.BindRestoreSandbox(owner, resource, "test-backend"))
				if dispatched {
					require.NoError(t, podoperation.StartRestoreBackend(owner))
				}
				return nil, createErr
			})
			require.ErrorIs(t, err, createErr)
			// Recover the durable pre-dispatch state as a fresh daemon would.
			c.podOperations.Delete(podOperationNamespace(ctx))
			manager, err = c.podOperationManager(ctx)
			require.NoError(t, err)
			cancelCtx, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			err = c.cancelPodOperation(cancelCtx, podoperation.Restore, "restore-operation")
			require.NoError(t, err)
			entries, err := os.ReadDir(filepath.Join(manager.StateDirectory(), "retired-sandboxes"))
			require.NoError(t, err)
			require.Empty(t, entries)
			require.NoError(t, c.sandboxNameIndex.Reserve(makeSandboxName(request.Config.Metadata), "replacement"))
			_, err = manager.RunWithMetadata(ctx, 2, "fresh", "request", target, func(context.Context) ([]byte, error) { return nil, nil })
			require.NoError(t, err)
			err = c.cancelPodOperation(cancelCtx, podoperation.Restore, "restore-operation")
			require.NoError(t, err)
			require.NoError(t, c.sandboxNameIndex.Reserve(makeSandboxName(request.Config.Metadata), "replacement"))
		})
	}
}

type operationRemovalSandboxService struct {
	restoreRemovalSandboxService
	controller sandbox.Controller
}

func (s *operationRemovalSandboxService) SandboxController(string) (sandbox.Controller, error) {
	return s.controller, nil
}

func (s *operationRemovalSandboxService) StopSandbox(context.Context, string, string, ...sandbox.StopOpt) error {
	return nil
}

func TestRemovePodSandboxRetiresRestoreOperation(t *testing.T) {
	for _, test := range []struct {
		name       string
		started    bool
		cleanupErr error
	}{
		{name: "prepared"},
		{name: "started", started: true},
		{name: "unsettled backend", started: true, cleanupErr: errdefs.ErrUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			c, ctx := newRestoreTransactionTestService(t)
			t.Cleanup(c.stopPodOperationRecovery)
			request := restoreTransactionRequest(t)
			record := addRestoreTransactionSandbox(t, ctx, c, "restored", request)
			sb, err := c.sandboxStore.Get(record.ID)
			require.NoError(t, err)
			sb.PodRestoreOperationID = "restore-operation"
			require.NoError(t, record.AddExtension(podsandbox.MetadataKey, &sb.Metadata))
			_, err = c.client.SandboxStore().Update(ctx, record, "extensions."+podsandbox.MetadataKey)
			require.NoError(t, err)
			require.NoError(t, c.sandboxNameIndex.Reserve(sb.Name, sb.ID))
			c.sandboxService = &operationRemovalSandboxService{controller: &checkpointControllerStub{supportsCancellation: true, cancelRestore: func(_ context.Context, id, operation string) error {
				require.Equal(t, sb.ID, id)
				require.Equal(t, "restore-operation", operation)
				return test.cleanupErr
			}}}
			manager, err := c.podOperationManager(ctx)
			require.NoError(t, err)
			const target = `["default","pod","new-uid",0]`
			_, err = manager.RunWithMetadata(ctx, 2, "restore-operation", "request", target, func(owner context.Context) ([]byte, error) {
				require.NoError(t, podoperation.SetReservation(owner, sb.ID))
				return nil, podoperation.SetResource(owner, sb.ID, "test-backend")
			})
			require.NoError(t, err)
			state := sandboxstore.StateNotReady
			if test.started {
				require.NoError(t, manager.Attach(ctx, 2, "restore-operation", func(context.Context) error { return nil }))
				state = sandboxstore.StateReady
			}
			// Reload both saved ownership sources as daemon recovery would.
			c.podOperations.Delete(podOperationNamespace(ctx))
			var saved sandboxstore.Metadata
			require.NoError(t, record.GetExtension(podsandbox.MetadataKey, &saved))
			c.sandboxStore.Delete(sb.ID)
			recovered := sandboxstore.NewSandbox(saved, sandboxstore.Status{State: state})
			recovered.Sandboxer = record.Sandboxer
			require.NoError(t, c.sandboxStore.Add(recovered))
			_, err = c.RemovePodSandbox(ctx, &runtime.RemovePodSandboxRequest{PodSandboxId: sb.ID})
			if test.cleanupErr != nil {
				require.ErrorIs(t, err, test.cleanupErr)
				_, err = c.client.SandboxStore().Get(ctx, sb.ID)
				require.NoError(t, err)
				require.Error(t, c.sandboxNameIndex.Reserve(sb.Name, "replacement"))
				manager, err = c.podOperationManager(ctx)
				require.NoError(t, err)
				_, err = manager.RunWithMetadata(ctx, 2, "fresh", "request", target, func(context.Context) ([]byte, error) { t.Fatal("unsettled target was reused"); return nil, nil })
				require.ErrorIs(t, err, podoperation.ErrDuplicate)
				return
			}
			require.NoError(t, err)
			_, err = c.client.SandboxStore().Get(ctx, sb.ID)
			require.ErrorIs(t, err, errdefs.ErrNotFound)
			manager, err = c.podOperationManager(ctx)
			require.NoError(t, err)
			_, err = manager.RunWithMetadata(ctx, 2, "restore-operation", "request", target, func(context.Context) ([]byte, error) { t.Fatal("old ID was reused"); return nil, nil })
			require.ErrorIs(t, err, podoperation.ErrDuplicate)
			require.NoError(t, c.sandboxNameIndex.Reserve(sb.Name, "replacement"))
			_, err = manager.RunWithMetadata(ctx, 2, "fresh", "request", target, func(context.Context) ([]byte, error) { return nil, nil })
			require.NoError(t, err)
		})
	}
}

func TestRestoredStartLocalRejectionPreservesPod(t *testing.T) {
	for _, status := range []containerstore.Status{
		{CreatedAt: 1, StartedAt: 2},
		{CreatedAt: 1, Starting: true},
		{CreatedAt: 1, Removing: true},
		{CreatedAt: 1},
	} {
		t.Run(fmt.Sprintf("status=%+v", status), func(t *testing.T) {
			c := newTestCRIServiceWithClient(nil, containerd.WithContainerStore(&fakeContainersStore{}))
			c.config.RootDir = t.TempDir()
			t.Cleanup(c.stopPodOperationRecovery)
			ctx := checkpointAPIContext(t)
			manager, err := c.podOperationManager(ctx)
			require.NoError(t, err)
			_, err = manager.Run(ctx, 2, "restore", "request", func(context.Context) ([]byte, error) { return nil, nil })
			require.NoError(t, err)
			backendContainer, err := c.client.LoadContainer(ctx, "container")
			require.NoError(t, err)
			cntr, err := containerstore.NewContainer(containerstore.Metadata{ID: "container", SandboxID: "sandbox", PodRestoreOperationID: "restore"}, containerstore.WithContainer(backendContainer), containerstore.WithFakeStatus(status))
			require.NoError(t, err)
			require.NoError(t, c.containerStore.Add(cntr))
			sibling, err := containerstore.NewContainer(containerstore.Metadata{ID: "sibling", SandboxID: "sandbox", PodRestoreOperationID: "restore"}, containerstore.WithFakeStatus(containerstore.Status{CreatedAt: 1, StartedAt: 2}))
			require.NoError(t, err)
			require.NoError(t, c.containerStore.Add(sibling))
			_, err = c.StartContainer(ctx, &runtime.StartContainerRequest{ContainerId: cntr.ID})
			require.Error(t, err)
			require.NotErrorIs(t, err, podoperation.ErrUncertain)
			record, err := podoperation.Read(manager.StateDirectory(), 2, "restore")
			require.NoError(t, err)
			require.False(t, record.Uncertain)
			require.False(t, record.Canceled)
			require.Zero(t, record.ChildWork)
			require.Equal(t, runtime.ContainerState_CONTAINER_RUNNING, sibling.Status.Get().State())
		})
	}
}

func TestRestoredRemovalCannotOvertakeStartingContainer(t *testing.T) {
	c := newTestCRIService()
	cntr, err := containerstore.NewContainer(containerstore.Metadata{ID: "container", PodRestoreOperationID: "restore"}, containerstore.WithFakeStatus(containerstore.Status{CreatedAt: 1, Starting: true, TaskCheckpointImage: "checkpoint"}))
	require.NoError(t, err)
	require.NoError(t, c.containerStore.Add(cntr))
	_, err = c.RemoveContainer(context.Background(), &runtime.RemoveContainerRequest{ContainerId: cntr.ID})
	require.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
	require.True(t, cntr.Status.Get().Starting)
	require.False(t, cntr.Status.Get().Removing)
	require.Equal(t, "checkpoint", cntr.Status.Get().TaskCheckpointImage)
}

func TestDisabledPodOperationStartupLeavesFreshRootAlone(t *testing.T) {
	c := newTestCRIService()
	disabled := false
	c.config.EnableCheckpointRestore = &disabled
	c.config.RootDir = t.TempDir()
	require.NoError(t, c.recoverPodOperations(t.Context()))
	require.NoDirExists(t, filepath.Join(c.config.RootDir, "pod-operations"))
}

func TestPodOperationStartupIsolatesUnreadableRecords(t *testing.T) {
	c, ctx := newRestoreTransactionTestService(t)
	t.Cleanup(c.stopPodOperationRecovery)
	disabled := false
	c.config.EnableCheckpointRestore = &disabled
	dir := podoperation.Directory(filepath.Join(c.config.RootDir, "pod-operations"), podOperationNamespace(ctx))
	m, err := podoperation.New(dir, "old-boot")
	require.NoError(t, err)
	_, err = m.Run(ctx, podoperation.Checkpoint, "source", "request", func(context.Context) ([]byte, error) { return nil, errors.New("interrupted") })
	require.Error(t, err)
	files, err := filepath.Glob(filepath.Join(dir, "*.json"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	require.NoError(t, os.WriteFile(files[0], []byte("{"), 0600))
	_, err = m.Run(ctx, podoperation.Restore, "other", "request", func(context.Context) ([]byte, error) { return nil, errors.New("interrupted") })
	require.Error(t, err)
	addSandbox := func(id string) {
		_, err := c.client.SandboxStore().Create(ctx, sandbox.Sandbox{ID: id, Runtime: sandbox.RuntimeOpts{Name: "io.containerd.runc.v2"}, Sandboxer: "podsandbox"})
		require.NoError(t, err)
		require.NoError(t, c.sandboxStore.Add(sandboxstore.NewSandbox(sandboxstore.Metadata{ID: id}, sandboxstore.Status{State: sandboxstore.StateReady})))
	}
	addSandbox("old")
	require.NoError(t, c.recoverPodOperations(ctx))
	require.Error(t, c.RetirePodOperations(ctx, "old"))
	require.Eventually(t, func() bool {
		r, err := podoperation.Read(dir, podoperation.Restore, "other")
		return err == nil && r.Settled
	}, time.Second, time.Millisecond)
	addSandbox("new")
	require.NoError(t, c.withPodResource(ctx, "new", func(context.Context) error { return nil }))
	require.NoError(t, c.RetirePodOperations(ctx, "new"))
	reopened, err := c.podOperationManager(ctx)
	require.NoError(t, err)
	_, err = reopened.Run(ctx, podoperation.Checkpoint, "another", "request", func(context.Context) ([]byte, error) {
		t.Fatal("admitted a checkpoint with unreadable state")
		return nil, nil
	})
	require.Error(t, err)
	saved, err := os.ReadFile(files[0])
	require.NoError(t, err)
	require.Equal(t, "{", string(saved))
}

func TestPodOperationStartupResumesCleanupWithoutRequests(t *testing.T) {
	c := newTestCRIService()
	c.config.RootDir = t.TempDir()
	t.Cleanup(c.stopPodOperationRecovery)
	ctx := namespaces.WithNamespace(context.Background(), "k8s.io")
	manager, err := c.podOperationManager(ctx)
	require.NoError(t, err)
	_, err = manager.RunWithMetadata(ctx, 2, "interrupted", "request", "target", func(context.Context) ([]byte, error) { return nil, errors.New("daemon interrupted") })
	require.Error(t, err)
	restarted := newTestCRIService()
	restarted.config.RootDir = c.config.RootDir
	t.Cleanup(restarted.stopPodOperationRecovery)
	require.NoError(t, restarted.recoverPodOperations(ctx))
	require.Eventually(t, func() bool {
		record, err := podoperation.Read(manager.StateDirectory(), 2, "interrupted")
		return err == nil && record.Canceled && record.Settled
	}, time.Second, time.Millisecond)
}

func TestIdentifiedRestoreDefersRollbackToCancellationOwner(t *testing.T) {
	for _, test := range []struct {
		name       string
		restoreErr error
		commitErr  error
	}{
		{name: "backend transport error", restoreErr: errdefs.ErrUnavailable},
		{name: "commit error", commitErr: errors.New("commit failed")},
	} {
		t.Run(test.name, func(t *testing.T) {
			manager, err := podoperation.New(t.TempDir(), "boot")
			require.NoError(t, err)
			request := restoreTransactionRequest(t)
			request.ContainerConfigs = request.ContainerConfigs[:1]
			options, err := restoreOptionsFromCRI(request)
			require.NoError(t, err)
			operations := &restoreOperationsStub{containerIDs: []string{"new-app"}, commitErr: test.commitErr}
			controller := &checkpointControllerStub{restore: func(context.Context, string, sandbox.PodRestoreOptions) (sandbox.PodRestoreResult, error) {
				return sandbox.PodRestoreResult{RestoredContainers: []sandbox.RestoredContainer{{ID: "new-app", Name: "app", TaskCheckpointImage: "prepared-image"}}}, test.restoreErr
			}}
			_, err = manager.Run(context.Background(), 2, "restore-operation", "request", func(owner context.Context) ([]byte, error) {
				_, err := restorePodResources(owner, request, options, controller, operations, false, nil)
				return nil, err
			})
			require.Error(t, err)
			for _, call := range operations.calls {
				require.NotContains(t, call, "remove:")
				require.NotContains(t, call, "delete:")
			}
			record, err := podoperation.Read(manager.StateDirectory(), 2, "restore-operation")
			require.NoError(t, err)
			if test.restoreErr != nil {
				require.True(t, record.Uncertain)
				require.Positive(t, record.ChildWork)
			}
		})
	}
}

type interruptedSandboxService struct {
	operationRemovalSandboxService
	createErr      error
	startErr       error
	createdSandbox sandbox.Sandbox
}

func (s *interruptedSandboxService) CreateSandbox(_ context.Context, info sandbox.Sandbox, _ ...sandbox.CreateOpt) error {
	s.createdSandbox = info
	return s.createErr
}

func (s *interruptedSandboxService) StartSandbox(ctx context.Context, _, _ string) (sandbox.ControllerInstance, error) {
	if err := podoperation.StartRestoreBackend(ctx); err != nil {
		return sandbox.ControllerInstance{}, err
	}
	return sandbox.ControllerInstance{}, s.startErr
}

func TestInterruptedRestoreSandboxRetainsResourcesUntilSettlement(t *testing.T) {
	for _, atStart := range []bool{false, true} {
		t.Run(fmt.Sprintf("start=%t", atStart), func(t *testing.T) {
			c, ctx := newRestoreTransactionTestService(t)
			t.Cleanup(c.stopPodOperationRecovery)
			c.config.Runtimes = map[string]criconfig.Runtime{"restore": {Type: "io.containerd.runc.v2", Sandboxer: "podsandbox", DisablePauseImagePull: true}}
			request := restoreTransactionRequest(t)
			request.Config.Linux = &runtime.LinuxPodSandboxConfig{SecurityContext: &runtime.LinuxSandboxSecurityContext{NamespaceOptions: &runtime.NamespaceOption{Network: runtime.NamespaceMode_NODE}}}
			backend := &interruptedSandboxService{}
			if atStart {
				backend.startErr = errdefs.ErrUnavailable
			} else {
				backend.createErr = errdefs.ErrUnavailable
			}
			canceledNative := false
			backend.controller = &checkpointControllerStub{cancelRestore: func(context.Context, string, string) error { canceledNative = true; return nil }}
			c.sandboxService = backend
			manager, err := c.podOperationManager(ctx)
			require.NoError(t, err)
			_, err = manager.Run(ctx, 2, "restore-operation", "request", func(owner context.Context) ([]byte, error) {
				return nil, podoperation.Join(owner, func(joined context.Context) error {
					_, err := c.runPodSandboxForRestore(joined, &runtime.RunPodSandboxRequest{Config: request.Config, RuntimeHandler: "restore"}, nil)
					return err
				})
			})
			require.ErrorIs(t, err, errdefs.ErrUnavailable)
			records, err := c.client.SandboxStore().List(ctx)
			require.NoError(t, err)
			require.Len(t, records, 1)
			owned, err := c.sandboxStore.Get(records[0].ID)
			require.NoError(t, err)
			require.Equal(t, sandboxstore.StateUnknown, owned.Status.Get().State)
			retainedLeases, err := c.client.LeasesService().List(ctx)
			require.NoError(t, err)
			require.Len(t, retainedLeases, 1)
			require.Empty(t, backend.removed)
			cleanupCtx, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			err = c.cancelPodOperation(cleanupCtx, podoperation.Restore, "restore-operation")
			require.NoError(t, err)
			records, err = c.client.SandboxStore().List(ctx)
			require.NoError(t, err)
			require.Empty(t, records)
			retainedLeases, err = c.client.LeasesService().List(ctx)
			require.NoError(t, err)
			require.Empty(t, retainedLeases)
			require.Equal(t, atStart, canceledNative)
		})
	}
}

type failingSandboxDeleteStore struct {
	sandbox.Store
	deleteErr error
}

func (s *failingSandboxDeleteStore) Delete(ctx context.Context, id string) error {
	if s.deleteErr != nil {
		return s.deleteErr
	}
	return s.Store.Delete(ctx, id)
}

func TestRestoreCancellationRetriesPersistentSandboxDeletion(t *testing.T) {
	c, ctx := newRestoreTransactionTestService(t)
	t.Cleanup(c.stopPodOperationRecovery)
	request := restoreTransactionRequest(t)
	record := addRestoreTransactionSandbox(t, ctx, c, "restored", request)
	original := c.client
	t.Cleanup(func() { require.NoError(t, original.Close()) })
	store := &failingSandboxDeleteStore{Store: original.SandboxStore(), deleteErr: errdefs.ErrUnavailable}
	var err error
	c.client, err = containerd.New("", containerd.WithServices(containerd.WithSandboxStore(store), containerd.WithContainerStore(original.ContainerService()), containerd.WithLeasesService(original.LeasesService())))
	require.NoError(t, err)
	c.sandboxService = &operationRemovalSandboxService{controller: &checkpointControllerStub{cancelRestore: func(context.Context, string, string) error { return nil }}}
	manager, err := c.podOperationManager(ctx)
	require.NoError(t, err)
	_, err = manager.RunWithMetadata(ctx, 2, "restore-operation", "request", "target", func(owner context.Context) ([]byte, error) {
		return nil, podoperation.SetResource(owner, record.ID, "backend")
	})
	require.NoError(t, err)
	cleanupCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	err = c.cancelPodOperation(cleanupCtx, podoperation.Restore, "restore-operation")
	require.ErrorIs(t, err, errdefs.ErrUnavailable)
	_, err = c.sandboxStore.Get(record.ID)
	require.NoError(t, err, "retain the in-memory owner until persistent deletion succeeds")
	store.deleteErr = nil
	err = c.cancelPodOperation(cleanupCtx, podoperation.Restore, "restore-operation")
	require.NoError(t, err)
	_, err = c.sandboxStore.Get(record.ID)
	require.ErrorIs(t, err, errdefs.ErrNotFound)
	_, err = c.client.SandboxStore().Get(ctx, record.ID)
	require.ErrorIs(t, err, errdefs.ErrNotFound)
	journal, err := podoperation.Read(manager.StateDirectory(), 2, "restore-operation")
	require.NoError(t, err)
	require.True(t, journal.Settled)
}

func TestRestoreSandboxUsesConfiguredShimPath(t *testing.T) {
	c, ctx := newRestoreTransactionTestService(t)
	c.config.Runtimes = map[string]criconfig.Runtime{"restore": {Type: "io.containerd.named.v2", Path: "/custom/containerd-shim-native-v2", Sandboxer: "shim"}}
	backend := &interruptedSandboxService{createErr: errdefs.ErrUnavailable}
	c.sandboxService = backend
	request := restoreTransactionRequest(t)
	request.Config.Linux = &runtime.LinuxPodSandboxConfig{SecurityContext: &runtime.LinuxSandboxSecurityContext{NamespaceOptions: &runtime.NamespaceOption{Network: runtime.NamespaceMode_NODE}}}
	_, err := c.runPodSandboxForRestore(ctx, &runtime.RunPodSandboxRequest{Config: request.Config, RuntimeHandler: "restore"}, nil)
	require.ErrorIs(t, err, errdefs.ErrUnavailable)
	require.Equal(t, "/custom/containerd-shim-native-v2", backend.createdSandbox.Runtime.Name)
}

// preparedRestoreTasks keeps real FIFO writers open while its tasks are CREATED,
// so the tests exercise the same log attachment across preparation and start.
type preparedRestoreTasks struct {
	tasks.TasksClient
	mu        sync.Mutex
	states    map[string]tasktypes.Status
	creates   map[string]*tasks.CreateTaskRequest
	starts    []string
	writers   map[string][]*os.File
	createErr error
	deletes   int
	exits     map[string]chan struct{}
	deleteErr error
}

func newPreparedRestoreTasks() *preparedRestoreTasks {
	return &preparedRestoreTasks{
		states: make(map[string]tasktypes.Status), creates: make(map[string]*tasks.CreateTaskRequest),
		writers: make(map[string][]*os.File), exits: make(map[string]chan struct{}),
	}
}

func (f *preparedRestoreTasks) Create(ctx context.Context, request *tasks.CreateTaskRequest, _ ...grpc.CallOption) (*tasks.CreateTaskResponse, error) {
	operation, identified, err := shimoperation.FromContext(ctx)
	if err != nil || !identified || operation.Kind != shimoperation.Restore || operation.ID != "restore" {
		return nil, errors.New("task creation has no restore owner")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, exists := f.creates[request.ContainerID]; exists {
		return nil, errdefs.ErrAlreadyExists
	}
	f.creates[request.ContainerID] = proto.Clone(request).(*tasks.CreateTaskRequest)
	f.states[request.ContainerID] = tasktypes.Status_CREATED
	f.exits[request.ContainerID] = make(chan struct{})
	for _, path := range []string{request.Stdout, request.Stderr} {
		if path == "" {
			continue
		}
		writer, err := os.OpenFile(path, os.O_WRONLY, 0)
		if err != nil {
			return nil, err
		}
		f.writers[request.ContainerID] = append(f.writers[request.ContainerID], writer)
	}
	if f.createErr != nil {
		return nil, f.createErr
	}
	return &tasks.CreateTaskResponse{Pid: 1234}, nil
}

func (f *preparedRestoreTasks) Get(_ context.Context, request *tasks.GetRequest, _ ...grpc.CallOption) (*tasks.GetResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	state, exists := f.states[request.ContainerID]
	if !exists {
		return nil, errdefs.ErrNotFound
	}
	return &tasks.GetResponse{Process: &tasktypes.Process{ID: request.ContainerID, Pid: 1234, Status: state}}, nil
}

func (f *preparedRestoreTasks) Start(_ context.Context, request *tasks.StartRequest, _ ...grpc.CallOption) (*tasks.StartResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.states[request.ContainerID] != tasktypes.Status_CREATED {
		return nil, errdefs.ErrFailedPrecondition
	}
	f.starts = append(f.starts, request.ContainerID)
	f.states[request.ContainerID] = tasktypes.Status_RUNNING
	if writers := f.writers[request.ContainerID]; len(writers) != 0 {
		if _, err := fmt.Fprintln(writers[0], "restored "+request.ContainerID); err != nil {
			return nil, err
		}
	}
	return &tasks.StartResponse{Pid: 1234}, nil
}

func (f *preparedRestoreTasks) Wait(ctx context.Context, request *tasks.WaitRequest, _ ...grpc.CallOption) (*tasks.WaitResponse, error) {
	f.mu.Lock()
	exited := f.exits[request.ContainerID]
	f.mu.Unlock()
	if exited != nil {
		select {
		case <-exited:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return &tasks.WaitResponse{}, nil
}

func (f *preparedRestoreTasks) Kill(_ context.Context, request *tasks.KillRequest, _ ...grpc.CallOption) (*emptypb.Empty, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.states[request.ContainerID] = tasktypes.Status_STOPPED
	f.closeTaskLocked(request.ContainerID)
	return &emptypb.Empty{}, nil
}

func (f *preparedRestoreTasks) Delete(_ context.Context, request *tasks.DeleteTaskRequest, _ ...grpc.CallOption) (*tasks.DeleteResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deletes++
	if f.deleteErr != nil {
		return nil, f.deleteErr
	}
	f.closeTaskLocked(request.ContainerID)
	delete(f.states, request.ContainerID)
	return &tasks.DeleteResponse{}, nil
}

func (f *preparedRestoreTasks) closeTaskLocked(id string) {
	for _, writer := range f.writers[id] {
		writer.Close()
	}
	delete(f.writers, id)
	if exited, exists := f.exits[id]; exists {
		close(exited)
		delete(f.exits, id)
	}
}

func (f *preparedRestoreTasks) close() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for id := range f.exits {
		f.closeTaskLocked(id)
	}
}

type preparedRestoreContainers struct{ containers.Store }

func (*preparedRestoreContainers) Get(_ context.Context, id string) (containers.Container, error) {
	return containers.Container{ID: id, Spec: &anypb.Any{Value: []byte(`{}`)}}, nil
}

func (*preparedRestoreContainers) Delete(context.Context, string) error { return nil }

func newPreparedRestoreService(t *testing.T, ids ...string) (*criService, *preparedRestoreTasks, context.Context, []containerstore.Container) {
	t.Helper()
	taskClient := newPreparedRestoreTasks()
	c := newTestCRIServiceWithClient(taskClient, containerd.WithContainerStore(&preparedRestoreContainers{}))
	c.ImageService = &fakeImageService{imageStore: imagestore.NewStore(nil, nil, nil)}
	c.config.RootDir = t.TempDir()
	c.containerEventsQ = eventq.New[*runtime.ContainerEventResponse](time.Minute, func(*runtime.ContainerEventResponse) {})
	require.NoError(t, c.sandboxStore.Add(sandboxstore.NewSandbox(
		sandboxstore.Metadata{ID: "sandbox", Config: &runtime.PodSandboxConfig{
			Linux: &runtime.LinuxPodSandboxConfig{SecurityContext: &runtime.LinuxSandboxSecurityContext{NamespaceOptions: &runtime.NamespaceOption{Network: runtime.NamespaceMode_NODE}}},
		}},
		sandboxstore.Status{State: sandboxstore.StateReady},
	)))
	ctx := namespaces.WithNamespace(t.Context(), "k8s.io")
	containers := make([]containerstore.Container, 0, len(ids))
	t.Cleanup(func() {
		c.stopPodOperationRecovery()
		for _, cntr := range containers {
			c.containerStore.Delete(cntr.ID)
		}
		taskClient.close()
		for _, cntr := range containers {
			cntr.IO.Cancel()
			require.NoError(t, cntr.IO.Close())
			cntr.IO.Wait()
		}
		c.containerEventsQ.Shutdown()
		require.NoError(t, c.client.Close())
	})
	for _, id := range ids {
		clientContainer, err := c.client.LoadContainer(ctx, id)
		require.NoError(t, err)
		containerIO, err := criio.NewContainerIO(id, criio.WithNewFIFOs(t.TempDir(), false, false))
		require.NoError(t, err)
		logPath := filepath.Join(t.TempDir(), "container.log")
		cntr, err := containerstore.NewContainer(containerstore.Metadata{
			ID: id, SandboxID: "sandbox", Config: &runtime.ContainerConfig{},
			PodRestoreOperationID: "restore", LogPath: logPath,
		}, containerstore.WithContainer(clientContainer), containerstore.WithContainerIO(containerIO),
			containerstore.WithStatus(containerstore.Status{CreatedAt: time.Now().UnixNano(), RestorePending: true}, filepath.Dir(logPath)))
		require.NoError(t, err)
		require.NoError(t, c.containerStore.Add(cntr))
		containers = append(containers, cntr)
	}
	return c, taskClient, ctx, containers
}

func TestRestorePreparesAllTasksWithoutExecuting(t *testing.T) {
	c, taskClient, ctx, containers := newPreparedRestoreService(t, "app", "sidecar")
	manager, err := c.podOperationManager(ctx)
	require.NoError(t, err)
	_, err = manager.Run(ctx, 2, "restore", "request", func(owner context.Context) ([]byte, error) {
		for _, cntr := range containers {
			require.NoError(t, c.saveContainerTaskCheckpoint(cntr.ID, ""))
			err := podoperation.Join(owner, func(joined context.Context) error { return c.prepareContainerTaskForRestore(joined, cntr.ID) })
			require.NoError(t, err)
			require.False(t, cntr.Status.Get().RestorePending)
			require.False(t, cntr.Status.Get().Starting)
			require.Zero(t, cntr.Status.Get().StartedAt)
			persisted, err := containerstore.LoadStatus(filepath.Dir(cntr.LogPath), cntr.ID)
			require.NoError(t, err)
			require.False(t, persisted.RestorePending)
			require.Equal(t, uint32(1234), persisted.Pid)
			// Starts are fenced even after a member has its native task, until the
			// operation has committed preparation for every member.
			err = manager.Attach(ctx, 2, "restore", func(context.Context) error {
				t.Fatal("started a member before all tasks were prepared")
				return nil
			})
			require.ErrorIs(t, err, podoperation.ErrUncertain)
		}
		require.Empty(t, taskClient.starts)
		require.Len(t, taskClient.creates, len(containers))
		return nil, nil
	})
	require.NoError(t, err)
	for _, cntr := range containers {
		log, err := os.ReadFile(cntr.LogPath)
		require.NoError(t, err)
		require.Empty(t, log)
		_, err = c.StartContainer(ctx, &runtime.StartContainerRequest{ContainerId: cntr.ID})
		require.NoError(t, err)
		require.Equal(t, runtime.ContainerState_CONTAINER_RUNNING, cntr.Status.Get().State())
		require.Eventually(t, func() bool {
			log, err := os.ReadFile(cntr.LogPath)
			return err == nil && strings.Contains(string(log), "stdout F restored "+cntr.ID)
		}, time.Second, time.Millisecond)
	}
	require.Equal(t, []string{"app", "sidecar"}, taskClient.starts)
	require.Len(t, taskClient.creates, len(containers), "StartContainer must reuse every prepared task and its IO")
	require.Zero(t, taskClient.deletes)
}

func TestRestoreStartDoesNotRecreateMissingOrUncertainTask(t *testing.T) {
	for _, nativeState := range []string{"missing", "unknown", "running"} {
		t.Run(nativeState, func(t *testing.T) {
			c, taskClient, ctx, containers := newPreparedRestoreService(t, "app")
			cntr := containers[0]
			manager, err := c.podOperationManager(ctx)
			require.NoError(t, err)
			_, err = manager.Run(ctx, 2, "restore", "request", func(owner context.Context) ([]byte, error) {
				return nil, podoperation.Join(owner, func(joined context.Context) error { return c.prepareContainerTaskForRestore(joined, cntr.ID) })
			})
			require.NoError(t, err)
			switch nativeState {
			case "missing":
				delete(taskClient.states, cntr.ID)
			case "unknown":
				taskClient.states[cntr.ID] = tasktypes.Status_UNKNOWN
			case "running":
				taskClient.states[cntr.ID] = tasktypes.Status_RUNNING
			}
			_, err = c.StartContainer(ctx, &runtime.StartContainerRequest{ContainerId: cntr.ID})
			require.Error(t, err)
			require.Equal(t, runtime.ContainerState_CONTAINER_UNKNOWN, cntr.Status.Get().State())
			require.Len(t, taskClient.creates, 1)
			require.Empty(t, taskClient.starts)
			require.Zero(t, taskClient.deletes, "the operation owner must settle native work before deletion")
		})
	}
}

func TestRestoreTaskPreparationRetainsUncertainIO(t *testing.T) {
	c, taskClient, ctx, containers := newPreparedRestoreService(t, "app")
	cntr := containers[0]
	taskClient.createErr = context.DeadlineExceeded
	manager, err := c.podOperationManager(ctx)
	require.NoError(t, err)
	_, err = manager.Run(ctx, 2, "restore", "request", func(owner context.Context) ([]byte, error) {
		return nil, podoperation.Join(owner, func(joined context.Context) error { return c.prepareContainerTaskForRestore(joined, cntr.ID) })
	})
	require.Error(t, err)
	status := cntr.Status.Get()
	require.True(t, status.RestorePending)
	require.True(t, status.Unknown)
	require.False(t, status.Starting)
	require.Zero(t, taskClient.deletes)
	require.Empty(t, taskClient.starts)
	_, err = os.Stat(cntr.IO.Config().Stdout)
	require.NoError(t, err, "native Task.Create may still own the FIFO after a lost reply")
	// The operation cancellation barrier has not run, so its admitted native task
	// must still be able to write to the original log stream.
	_, err = fmt.Fprintln(taskClient.writers[cntr.ID][0], "still owned")
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		log, err := os.ReadFile(cntr.LogPath)
		return err == nil && strings.Contains(string(log), "still owned")
	}, time.Second, time.Millisecond)
}

func TestRestoreTaskPreparationRetainsTaskAfterStatusFailure(t *testing.T) {
	c, taskClient, ctx, containers := newPreparedRestoreService(t, "app")
	cntr := containers[0]
	statusPath := filepath.Join(filepath.Dir(cntr.LogPath), "status")
	require.NoError(t, os.Rename(statusPath, statusPath+".saved"))
	require.NoError(t, os.Mkdir(statusPath, 0700))
	manager, err := c.podOperationManager(ctx)
	require.NoError(t, err)
	_, err = manager.Run(ctx, 2, "restore", "request", func(owner context.Context) ([]byte, error) {
		return nil, podoperation.Join(owner, func(joined context.Context) error { return c.prepareContainerTaskForRestore(joined, cntr.ID) })
	})
	require.ErrorContains(t, err, "failed to checkpoint status")
	require.NoError(t, os.Remove(statusPath))
	require.NoError(t, os.Rename(statusPath+".saved", statusPath))
	require.True(t, cntr.Status.Get().Unknown)
	require.True(t, cntr.Status.Get().RestorePending)
	require.False(t, cntr.Status.Get().Starting)
	persisted, err := containerstore.LoadStatus(filepath.Dir(cntr.LogPath), cntr.ID)
	require.NoError(t, err)
	require.True(t, persisted.RestorePending)
	require.Zero(t, persisted.Pid)
	require.Equal(t, tasktypes.Status_CREATED, taskClient.states[cntr.ID])
	require.Zero(t, taskClient.deletes)
	require.Empty(t, taskClient.starts)
}

func TestRemovePreparedRestoreTask(t *testing.T) {
	for _, canceled := range []bool{false, true} {
		t.Run(fmt.Sprintf("canceled=%t", canceled), func(t *testing.T) {
			c, taskClient, ctx, containers := newPreparedRestoreService(t, "app")
			cntr := containers[0]
			manager, err := c.podOperationManager(ctx)
			require.NoError(t, err)
			_, err = manager.Run(ctx, 2, "restore", "request", func(owner context.Context) ([]byte, error) {
				require.NoError(t, podoperation.SetResource(owner, "sandbox", "shim"))
				return nil, podoperation.Join(owner, func(joined context.Context) error { return c.prepareContainerTaskForRestore(joined, cntr.ID) })
			})
			require.NoError(t, err)
			fifoPath := cntr.IO.Config().Stdout
			if canceled {
				err = manager.Cancel(ctx, 2, "restore", func(cleanup context.Context, record podoperation.Record) error {
					require.Equal(t, "sandbox", record.ResourceID)
					require.Zero(t, taskClient.deletes)
					require.FileExists(t, fifoPath)
					// This fixture models backend settlement before the cleanup
					// owner removes the prepared resources.
					_, err := c.RemoveContainer(cleanup, &runtime.RemoveContainerRequest{ContainerId: cntr.ID})
					return err
				})
			} else {
				_, err = c.RemoveContainer(ctx, &runtime.RemoveContainerRequest{ContainerId: cntr.ID})
			}
			require.NoError(t, err)
			require.Equal(t, 1, taskClient.deletes)
			require.Empty(t, taskClient.states)
			require.Empty(t, taskClient.starts)
			_, err = c.containerStore.Get(cntr.ID)
			require.ErrorIs(t, err, errdefs.ErrNotFound)
			require.NoFileExists(t, fifoPath)
		})
	}
}

func TestRemovePreparedRestoreTaskRetainsOwnerAfterDeleteFailure(t *testing.T) {
	c, taskClient, ctx, containers := newPreparedRestoreService(t, "app")
	cntr := containers[0]
	manager, err := c.podOperationManager(ctx)
	require.NoError(t, err)
	_, err = manager.Run(ctx, 2, "restore", "request", func(owner context.Context) ([]byte, error) {
		require.NoError(t, podoperation.SetResource(owner, "sandbox", "shim"))
		return nil, podoperation.Join(owner, func(joined context.Context) error { return c.prepareContainerTaskForRestore(joined, cntr.ID) })
	})
	require.NoError(t, err)
	taskClient.deleteErr = context.DeadlineExceeded
	_, err = c.RemoveContainer(ctx, &runtime.RemoveContainerRequest{ContainerId: cntr.ID})
	require.ErrorContains(t, err, "failed to delete prepared restore task")
	retained, err := c.containerStore.Get(cntr.ID)
	require.NoError(t, err)
	require.False(t, retained.Status.Get().Removing)
	require.FileExists(t, retained.IO.Config().Stdout)
	taskClient.deleteErr = nil
	_, err = c.RemoveContainer(ctx, &runtime.RemoveContainerRequest{ContainerId: cntr.ID})
	require.NoError(t, err)
	require.Equal(t, 2, taskClient.deletes)
	require.NoFileExists(t, retained.IO.Config().Stdout)
}

func TestRestoreValidationReleasesTargetAfterCancellation(t *testing.T) {
	c, _ := newRestoreTransactionTestService(t)
	t.Cleanup(c.stopPodOperationRecovery)
	ctx := checkpointAPIContext(t)
	request := restoreTransactionRequest(t)
	request.Config.Linux = &runtime.LinuxPodSandboxConfig{SecurityContext: &runtime.LinuxSandboxSecurityContext{
		NamespaceOptions: &runtime.NamespaceOption{CgroupnsOptions: &runtime.CgroupNamespace{}},
	}}
	_, err := c.runPodOperation(ctx, podoperation.Restore, "restore-operation", request, func(ctx context.Context) (proto.Message, error) {
		opts, err := restoreOptionsFromCRI(request)
		require.NoError(t, err)
		return restorePodResources(ctx, request, opts, &checkpointControllerStub{}, c, false, nil)
	})
	require.ErrorContains(t, err, "cgroup namespace options must not be set for sandbox")
	require.Empty(t, c.sandboxStore.List())
	err = c.cancelPodOperation(ctx, podoperation.Restore, "restore-operation")
	require.NoError(t, err)
	request.Config.Linux = nil

	_, err = c.runPodOperation(ctx, podoperation.Restore, "corrected", request, func(context.Context) (proto.Message, error) {
		return &runtime.RestorePodResponse{}, nil
	})
	require.NoError(t, err)
}
