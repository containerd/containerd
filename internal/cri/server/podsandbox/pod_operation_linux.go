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

package podsandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	operationapi "github.com/containerd/containerd/api/runtime/podoperation/v1"
	runtimev2 "github.com/containerd/containerd/v2/core/runtime/v2"
	"github.com/containerd/containerd/v2/internal/cri/server/podoperation"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/pkg/protobuf/types"
	shimpodoperation "github.com/containerd/containerd/v2/pkg/shim/podoperation"
	"github.com/containerd/errdefs"
	"github.com/containerd/errdefs/pkg/errgrpc"
	"github.com/containerd/ttrpc"
	"google.golang.org/grpc"
)

func (c *CheckpointService) operationRecoveryAllowed(ctx context.Context, namespace string, kind int32, id string) error {
	if id == "" {
		if podoperation.ID(ctx) != "" {
			return podoperation.ErrUncertain
		}
		return nil
	}
	if podoperation.ID(ctx) != id {
		return podoperation.ErrUncertain
	}
	if !filepath.IsAbs(c.operationsDir) {
		return errors.New("pod operation state directory must be absolute")
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return err
	}
	return podoperation.CanRecover(ctx, podoperation.Directory(c.operationsDir, namespace), strings.TrimSpace(string(boot)), kind, id)
}

func (c *CheckpointService) CancelCheckpoint(ctx context.Context, sandboxID, operationID string) error {
	return c.finishCheckpoint(ctx, sandboxID, operationID, false)
}
func (c *CheckpointService) finishCheckpoint(ctx context.Context, sandboxID, operationID string, quiesce bool) error {
	namespace, err := namespaces.NamespaceRequired(ctx)
	if err != nil {
		return err
	}
	if err := c.operationRecoveryAllowed(ctx, namespace, 1, operationID); err != nil {
		return err
	}
	key := podCheckpointKey(namespace, sandboxID)
	if _, busy := c.podCheckpointsInProgress.LoadOrStore(key, struct{}{}); busy {
		return errdefs.ErrAlreadyExists
	}
	defer c.podCheckpointsInProgress.Delete(key)
	marker, markerErr := readPodCheckpointMarker(c.podCheckpointMarkerPath(namespace, sandboxID))
	if markerErr != nil && !errors.Is(markerErr, os.ErrNotExist) {
		return markerErr
	}
	if markerErr == nil {
		if marker.OperationID != operationID || marker.Namespace != namespace || marker.SandboxID != sandboxID {
			return podoperation.ErrUncertain
		}
		// A canceled pause may have left the parent frozen. Native cleanup
		// needs that parent thawed while the per-task fence joins its work.
		if !marker.TasksResumed {
			freezer, err := loadPodCgroupFreezer(marker.CgroupParent)
			if err != nil {
				return err
			}
			if err := freezer.Thaw(ctx); err != nil {
				return err
			}
		}
	}
	if operationID != "" {
		if err := c.shimPodOperationBarrier(ctx, sandboxID, shimpodoperation.Checkpoint, operationID, quiesce); err != nil {
			return err
		}
	}
	if errors.Is(markerErr, os.ErrNotExist) {
		return nil
	}
	return podoperation.Join(ctx, func(joined context.Context) error { return c.recoverPodCheckpointMarkerOwned(joined, marker) })
}

func (c *CheckpointService) CancelRestore(ctx context.Context, sandboxID, operationID string) error {
	namespace, err := namespaces.NamespaceRequired(ctx)
	if err != nil {
		return err
	}
	if err := c.operationRecoveryAllowed(ctx, namespace, 2, operationID); err != nil {
		return err
	}
	if operationID == "" {
		return errdefs.ErrInvalidArgument
	}
	if err := c.shimPodOperationBarrier(ctx, sandboxID, shimpodoperation.Restore, operationID, true); err != nil {
		return err
	}
	if err := c.cancelShimPodOperation(ctx, sandboxID, shimpodoperation.Restore, operationID); err != nil {
		return err
	}
	return shimpodoperation.CleanupCheckpointInputs(ctx, c.runtimeRoot, shimpodoperation.Operation{Kind: shimpodoperation.Restore, ID: operationID})
}

func (c *CheckpointService) QuiesceCheckpoint(ctx context.Context, sandboxID, operationID string) error {
	return c.finishCheckpoint(ctx, sandboxID, operationID, true)
}

func (c *CheckpointService) QuiesceRestore(ctx context.Context, sandboxID, operationID string) error {
	namespace, err := namespaces.NamespaceRequired(ctx)
	if err != nil {
		return err
	}
	if err := c.operationRecoveryAllowed(ctx, namespace, 2, operationID); err != nil {
		return err
	}
	if err := c.shimPodOperationBarrier(ctx, sandboxID, shimpodoperation.Restore, operationID, true); err != nil {
		return err
	}
	return shimpodoperation.CleanupCheckpointInputs(ctx, c.runtimeRoot, shimpodoperation.Operation{Kind: shimpodoperation.Restore, ID: operationID})
}

func (c *CheckpointService) podOperationShim(ctx context.Context, id string) (runtimev2.ShimInstance, error) {
	if c.shims == nil {
		return nil, errdefs.ErrNotImplemented
	}
	shim, err := c.shims.Get(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("pod operation shim %q is unavailable: %w", id, err)
	}
	return shim, nil
}

func (c *CheckpointService) cancelShimPodOperation(ctx context.Context, sandboxID, kind, id string) error {
	return c.shimPodOperationBarrier(ctx, sandboxID, kind, id, false)
}
func (c *CheckpointService) shimPodOperationBarrier(ctx context.Context, sandboxID, kind, id string, quiesce bool) error {
	shim, err := c.podOperationShim(ctx, sandboxID)
	if err != nil {
		return err
	}
	request := &operationapi.OperationRequest{Kind: kind, OperationID: id}
	switch client := shim.Client().(type) {
	case *ttrpc.Client:
		if quiesce {
			_, err = operationapi.NewTTRPCPodOperationClient(client).Quiesce(ctx, request)
		} else {
			_, err = operationapi.NewTTRPCPodOperationClient(client).Cancel(ctx, request)
		}
	case grpc.ClientConnInterface:
		if quiesce {
			_, err = operationapi.NewPodOperationClient(client).Quiesce(ctx, request)
		} else {
			_, err = operationapi.NewPodOperationClient(client).Cancel(ctx, request)
		}
	default:
		return errdefs.ErrNotImplemented
	}
	return errgrpc.ToNative(err)
}

func (c *CheckpointService) checkPodOperationShim(ctx context.Context, sandboxID string, capture bool, containerIDs ...string) error {
	shim, err := c.podOperationShim(ctx, sandboxID)
	if err != nil {
		return err
	}
	address, _ := shim.Endpoint()
	for _, id := range containerIDs {
		candidate, err := c.podOperationShim(ctx, id)
		if err != nil {
			return err
		}
		endpoint, _ := candidate.Endpoint()
		if endpoint != address {
			return fmt.Errorf("pod checkpoint containers must share their sandbox's operation-aware shim: %w", errdefs.ErrNotImplemented)
		}
	}
	var capabilities *operationapi.CapabilitiesResponse
	switch client := shim.Client().(type) {
	case *ttrpc.Client:
		capabilities, err = operationapi.NewTTRPCPodOperationClient(client).Capabilities(ctx, &types.Empty{})
	case grpc.ClientConnInterface:
		capabilities, err = operationapi.NewPodOperationClient(client).Capabilities(ctx, &types.Empty{})
	default:
		return errdefs.ErrNotImplemented
	}
	if err != nil {
		return errgrpc.ToNative(err)
	}
	if !capabilities.GetCompletionBarrier() || !capabilities.GetQuiescence() || (capture && !capabilities.GetCheckpointStorageIsolation()) {
		return errdefs.ErrNotImplemented
	}
	return nil
}
