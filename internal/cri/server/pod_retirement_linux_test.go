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
	"testing"
	"time"

	"github.com/containerd/containerd/v2/core/sandbox"
	criconfig "github.com/containerd/containerd/v2/internal/cri/config"
	"github.com/containerd/containerd/v2/internal/cri/server/podoperation"
	"github.com/containerd/containerd/v2/internal/cri/server/podsandbox"
	containerstore "github.com/containerd/containerd/v2/internal/cri/store/container"
	sandboxstore "github.com/containerd/containerd/v2/internal/cri/store/sandbox"
	"github.com/containerd/errdefs"
	"github.com/stretchr/testify/require"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
)

type retirementControllerStub struct {
	*checkpointControllerStub
	quiesce func(context.Context, string, string) error
}

func (c *retirementControllerStub) QuiesceCheckpoint(ctx context.Context, sandboxID, operationID string) error {
	return c.quiesce(ctx, sandboxID, operationID)
}
func (c *retirementControllerStub) QuiesceRestore(ctx context.Context, sandboxID, operationID string) error {
	return c.quiesce(ctx, sandboxID, operationID)
}

func TestNormalRestoreRetirementRequiresDestructiveBackendReceipt(t *testing.T) {
	for _, acknowledged := range []bool{false, true} {
		t.Run(map[bool]string{true: "destructive ack", false: "quiescence only"}[acknowledged], func(t *testing.T) {
			c, ctx := newRestoreTransactionTestService(t)
			t.Cleanup(c.stopPodOperationRecovery)
			request := restoreTransactionRequest(t)
			saved := addRestoreTransactionSandbox(t, ctx, c, "restored", request)
			sb, err := c.sandboxStore.Get(saved.ID)
			require.NoError(t, err)
			sb.PodRestoreOperationID = "restore-operation"
			require.NoError(t, saved.AddExtension(podsandbox.MetadataKey, &sb.Metadata))
			_, err = c.client.SandboxStore().Update(ctx, saved, "extensions."+podsandbox.MetadataKey)
			require.NoError(t, err)
			c.sandboxStore.Delete(sb.ID)
			recovered := sandboxstore.NewSandbox(sb.Metadata, sb.Status.Get())
			recovered.Sandboxer = sb.Sandboxer
			require.NoError(t, c.sandboxStore.Add(recovered))
			barriers, nativeCalls := 0, 0
			shimGone := false
			backend := &retirementControllerStub{checkpointControllerStub: &checkpointControllerStub{supportsCancellation: true, cancelRestore: func(_ context.Context, id, operation string) error {
				require.Equal(t, sb.ID, id)
				require.Equal(t, "restore-operation", operation)
				if shimGone {
					return errdefs.ErrNotFound
				}
				nativeCalls++
				return nil
			}}, quiesce: func(_ context.Context, id, operation string) error {
				require.Equal(t, sb.ID, id)
				require.Equal(t, "restore-operation", operation)
				barriers++
				return nil
			}}
			c.sandboxService = &operationRemovalSandboxService{controller: backend}
			manager, err := c.podOperationManager(ctx)
			require.NoError(t, err)
			_, err = manager.Run(ctx, 2, "restore-operation", "request", func(owner context.Context) ([]byte, error) {
				return nil, podoperation.SetResource(owner, sb.ID, "test-backend")
			})
			require.NoError(t, err)
			require.NoError(t, c.RetirePodOperations(ctx, sb.ID))
			if acknowledged {
				require.NoError(t, c.settleStoppedPodOperations(ctx, sb.ID))
			}
			_, err = c.sandboxStore.Get(sb.ID)
			require.NoError(t, err, "ordinary stop retains CRI metadata")
			shimGone = true
			c.podOperations.Delete(podOperationNamespace(ctx))
			_, err = c.RemovePodSandbox(checkpointAPIContext(t), &runtime.RemovePodSandboxRequest{PodSandboxId: sb.ID})
			if !acknowledged {
				require.ErrorIs(t, err, errdefs.ErrNotFound)
				require.Zero(t, nativeCalls)
				return
			}
			require.NoError(t, err)
			require.Equal(t, 1, barriers)
			require.Equal(t, 1, nativeCalls)
			_, err = c.sandboxStore.Get(sb.ID)
			require.ErrorIs(t, err, errdefs.ErrNotFound)
		})
	}
}

func TestSourceCheckpointCancellationConsumesNormalRetirement(t *testing.T) {
	c := newTestCRIService()
	c.config.RootDir = t.TempDir()
	t.Cleanup(c.stopPodOperationRecovery)
	ctx := checkpointAPIContext(t)
	barriers, nativeCalls := 0, 0
	c.sandboxService = &checkpointSandboxService{controller: &retirementControllerStub{checkpointControllerStub: &checkpointControllerStub{cancelCheckpoint: func(context.Context, string, string) error { nativeCalls++; return nil }}, quiesce: func(context.Context, string, string) error { barriers++; return nil }}}
	manager, err := c.podOperationManager(ctx)
	require.NoError(t, err)
	_, err = manager.Run(ctx, 1, "checkpoint", "request", func(owner context.Context) ([]byte, error) {
		if err := podoperation.SetResource(owner, "sandbox", "podsandbox"); err != nil {
			return nil, err
		}
		return nil, errdefs.ErrUnavailable
	})
	require.ErrorIs(t, err, errdefs.ErrUnavailable)
	require.NoError(t, c.RetirePodOperations(ctx, "sandbox"))
	c.podOperations.Delete(podOperationNamespace(ctx))
	err = c.cancelPodOperation(ctx, podoperation.Checkpoint, "checkpoint")
	require.NoError(t, err)
	require.Equal(t, 1, barriers)
	require.Equal(t, 1, nativeCalls)
}

type controllerWithoutQuiescence struct {
	sandbox.Controller
	sandbox.CheckpointController
	sandbox.CheckpointCapabilityController
	sandbox.CheckpointOperationController
}

func TestRestoreRejectsMissingNormalRetirementBeforeEffects(t *testing.T) {
	c, ctx := newRestoreTransactionTestService(t)
	t.Cleanup(c.stopPodOperationRecovery)
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	c.config.Runtimes = map[string]criconfig.Runtime{"vm-runtime": {Sandboxer: "test-backend", Type: "io.containerd.runc.v2"}}
	backend := &checkpointControllerStub{supportsCancellation: true, restore: func(context.Context, string, sandbox.PodRestoreOptions) (sandbox.PodRestoreResult, error) {
		t.Fatal("restore reached an incomplete controller")
		return sandbox.PodRestoreResult{}, nil
	}}
	c.sandboxService = &checkpointSandboxService{controller: controllerWithoutQuiescence{CheckpointController: backend, CheckpointCapabilityController: backend, CheckpointOperationController: backend}}
	_, err := c.RestorePod(ctx, restoreTransactionRequest(t))
	require.ErrorIs(t, err, errdefs.ErrNotImplemented)
	require.Empty(t, c.sandboxStore.List())
	require.Empty(t, c.containerStore.List())
}

func TestRetiredSandboxRejectsOrdinaryCreateAndColdStart(t *testing.T) {
	c, ctx := newRestoreTransactionTestService(t)
	t.Cleanup(c.stopPodOperationRecovery)
	request := restoreTransactionRequest(t)
	saved := addRestoreTransactionSandbox(t, ctx, c, "restored", request)
	enabled := true
	c.config.EnableCheckpointRestore = &enabled
	require.NoError(t, c.RetirePodOperations(ctx, saved.ID))
	_, err := c.CreateContainer(ctx, &runtime.CreateContainerRequest{PodSandboxId: saved.ID, Config: request.ContainerConfigs[0], SandboxConfig: request.Config})
	require.ErrorIs(t, err, podoperation.ErrCanceled)
	cold, err := containerstore.NewContainer(containerstore.Metadata{ID: "cold-restart", SandboxID: saved.ID}, containerstore.WithFakeStatus(containerstore.Status{}))
	require.NoError(t, err)
	require.NoError(t, c.containerStore.Add(cold))
	require.Empty(t, cold.PodRestoreOperationID)
	_, err = c.StartContainer(ctx, &runtime.StartContainerRequest{ContainerId: cold.ID})
	require.ErrorIs(t, err, podoperation.ErrCanceled)
}
