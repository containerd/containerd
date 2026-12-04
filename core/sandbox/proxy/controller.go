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

package proxy

import (
	"context"
	"time"

	api "github.com/containerd/containerd/api/services/sandbox/v1"
	"github.com/containerd/containerd/api/types"
	"github.com/containerd/errdefs"
	"github.com/containerd/errdefs/pkg/errgrpc"
	"github.com/containerd/log"
	"github.com/containerd/typeurl/v2"
	imagespec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/core/sandbox"
)

// remoteSandboxController is a low level GRPC client for containerd's sandbox controller service
type remoteSandboxController struct {
	client        api.ControllerClient
	sandboxerName string
}

var _ sandbox.Controller = (*remoteSandboxController)(nil)

type remoteCheckpointSandboxController struct {
	*remoteSandboxController
	checkpoint api.CheckpointClient
}

var _ sandbox.Controller = (*remoteCheckpointSandboxController)(nil)
var _ sandbox.CheckpointController = (*remoteCheckpointSandboxController)(nil)

// NewSandboxController creates a client for a sandbox controller.
func NewSandboxController(client api.ControllerClient, name string) sandbox.Controller {
	return &remoteSandboxController{client: client, sandboxerName: name}
}

// NewSandboxControllerWithCheckpoint connects the optional checkpoint service
// without changing the established Controller constructor or wire service.
func NewSandboxControllerWithCheckpoint(client api.ControllerClient, name string, checkpoint api.CheckpointClient) sandbox.Controller {
	controller := &remoteSandboxController{client: client, sandboxerName: name}
	if checkpoint == nil {
		return controller
	}
	return &remoteCheckpointSandboxController{remoteSandboxController: controller, checkpoint: checkpoint}
}

func (s *remoteSandboxController) Create(ctx context.Context, sandboxInfo sandbox.Sandbox, opts ...sandbox.CreateOpt) error {
	var options sandbox.CreateOptions
	for _, opt := range opts {
		if err := opt(&options); err != nil {
			return err
		}
	}
	if options.RuntimePath != "" {
		// ControllerCreateRequest has no field for it; the remote controller
		// starts whatever the runtime name resolves to.
		log.G(ctx).WithFields(log.Fields{
			"runtime_path": options.RuntimePath,
			"runtime":      sandboxInfo.Runtime.Name,
		}).Warn("runtime path is not forwarded to a remote sandbox controller, which resolves the runtime name instead")
	}
	apiSandbox := sandbox.ToProto(&sandboxInfo)
	req := &api.ControllerCreateRequest{
		SandboxID:   sandboxInfo.ID,
		Rootfs:      mount.ToProto(options.Rootfs),
		Options:     typeurl.MarshalProto(options.Options),
		NetnsPath:   options.NetNSPath,
		Annotations: options.Annotations,
		Sandbox:     apiSandbox,
		Sandboxer:   s.sandboxerName,
	}
	req.PrepareRestore = options.PrepareRestore.ToProto()
	_, err := s.client.Create(ctx, req)
	if err != nil {
		return errgrpc.ToNative(err)
	}

	return nil
}

func (s *remoteSandboxController) Start(ctx context.Context, sandboxID string) (sandbox.ControllerInstance, error) {
	resp, err := s.client.Start(ctx, &api.ControllerStartRequest{
		SandboxID: sandboxID,
		Sandboxer: s.sandboxerName,
	})
	if err != nil {
		return sandbox.ControllerInstance{}, errgrpc.ToNative(err)
	}

	return sandbox.ControllerInstance{
		SandboxID: sandboxID,
		Pid:       resp.GetPid(),
		CreatedAt: resp.GetCreatedAt().AsTime(),
		Labels:    resp.GetLabels(),
		Address:   resp.GetAddress(),
		Version:   resp.GetVersion(),
		Spec:      resp.GetSpec(),
	}, nil
}

func (s *remoteSandboxController) Platform(ctx context.Context, sandboxID string) (imagespec.Platform, error) {
	resp, err := s.client.Platform(ctx, &api.ControllerPlatformRequest{
		SandboxID: sandboxID,
		Sandboxer: s.sandboxerName,
	})
	if err != nil {
		return imagespec.Platform{}, errgrpc.ToNative(err)
	}

	platform := resp.GetPlatform()
	return imagespec.Platform{
		Architecture: platform.GetArchitecture(),
		OS:           platform.GetOS(),
		Variant:      platform.GetVariant(),
	}, nil
}

func (s *remoteSandboxController) Stop(ctx context.Context, sandboxID string, opts ...sandbox.StopOpt) error {
	var soptions sandbox.StopOptions
	for _, opt := range opts {
		opt(&soptions)
	}
	req := &api.ControllerStopRequest{
		SandboxID: sandboxID,
		Sandboxer: s.sandboxerName,
	}
	if soptions.Timeout != nil {
		req.TimeoutSecs = uint32(soptions.Timeout.Seconds())
	}
	_, err := s.client.Stop(ctx, req)
	if err != nil {
		return errgrpc.ToNative(err)
	}

	return nil
}

func (s *remoteSandboxController) Shutdown(ctx context.Context, sandboxID string) error {
	_, err := s.client.Shutdown(ctx, &api.ControllerShutdownRequest{
		SandboxID: sandboxID,
		Sandboxer: s.sandboxerName,
	})
	if err != nil {
		return errgrpc.ToNative(err)
	}

	return nil
}

func (s *remoteSandboxController) Wait(ctx context.Context, sandboxID string) (sandbox.ExitStatus, error) {
	// For remote sandbox controllers, the controller process may restart,
	// we have to retry if the error indicates that it is the grpc disconnection.
	var (
		resp          *api.ControllerWaitResponse
		err           error
		retryInterval time.Duration = 128
	)
	for {
		resp, err = s.client.Wait(ctx, &api.ControllerWaitRequest{
			SandboxID: sandboxID,
			Sandboxer: s.sandboxerName,
		})
		if err != nil {
			grpcErr := errgrpc.ToNative(err)
			if !errdefs.IsUnavailable(grpcErr) {
				return sandbox.ExitStatus{}, grpcErr
			}
			select {
			case <-time.After(retryInterval * time.Millisecond):
				if retryInterval < 4096 {
					retryInterval = retryInterval << 1
				}
				continue
			case <-ctx.Done():
				return sandbox.ExitStatus{}, grpcErr
			}
		}
		break
	}

	return sandbox.ExitStatus{
		ExitStatus: resp.GetExitStatus(),
		ExitedAt:   resp.GetExitedAt().AsTime(),
	}, nil
}

func (s *remoteSandboxController) Status(ctx context.Context, sandboxID string, verbose bool) (sandbox.ControllerStatus, error) {
	resp, err := s.client.Status(ctx, &api.ControllerStatusRequest{
		SandboxID: sandboxID,
		Verbose:   verbose,
		Sandboxer: s.sandboxerName,
	})
	if err != nil {
		return sandbox.ControllerStatus{}, errgrpc.ToNative(err)
	}
	return sandbox.ControllerStatus{
		SandboxID: sandboxID,
		Pid:       resp.GetPid(),
		State:     resp.GetState(),
		Info:      resp.GetInfo(),
		CreatedAt: resp.GetCreatedAt().AsTime(),
		ExitedAt:  resp.GetExitedAt().AsTime(),
		Extra:     resp.GetExtra(),
		Address:   resp.GetAddress(),
		Version:   resp.GetVersion(),
	}, nil
}

func (s *remoteSandboxController) Metrics(ctx context.Context, sandboxID string) (*types.Metric, error) {
	resp, err := s.client.Metrics(ctx, &api.ControllerMetricsRequest{
		SandboxID: sandboxID,
		Sandboxer: s.sandboxerName,
	})
	if err != nil {
		return nil, errgrpc.ToNative(err)
	}
	return resp.Metrics, nil
}

func (s *remoteSandboxController) Update(
	ctx context.Context,
	sandboxID string,
	sb sandbox.Sandbox,
	fields ...string) error {
	apiSandbox := sandbox.ToProto(&sb)
	_, err := s.client.Update(ctx, &api.ControllerUpdateRequest{
		SandboxID: sandboxID,
		Sandbox:   apiSandbox,
		Fields:    fields,
	})
	if err != nil {
		return errgrpc.ToNative(err)
	}
	return nil
}

func (s *remoteCheckpointSandboxController) CheckpointPod(ctx context.Context, id string, opts sandbox.PodCheckpointOptions) error {
	generic, err := opts.SandboxOptions()
	if err != nil {
		return err
	}
	_, err = s.remoteSandboxController.Checkpoint(ctx, id, generic)
	return err
}

func (s *remoteCheckpointSandboxController) PrepareRestoreContainers(ctx context.Context, sandboxID string, opts sandbox.PodRestoreOptions) (sandbox.PodRestoreResult, error) {
	if err := sandbox.ValidateOperationID(opts.OperationID); err != nil {
		return sandbox.PodRestoreResult{}, err
	}
	containers := restoreContainersToProto(opts.Containers)
	resp, err := s.checkpoint.PrepareRestoreContainers(ctx, &api.ControllerPrepareRestoreContainersRequest{
		OperationID:    opts.OperationID,
		SandboxID:      sandboxID,
		CheckpointPath: opts.CheckpointPath,
		SandboxConfig:  typeurl.MarshalProto(opts.SandboxConfig),
		Containers:     containers,
		Options:        opts.Options,
		Sandboxer:      s.sandboxerName,
	})
	if err != nil {
		return sandbox.PodRestoreResult{}, errgrpc.ToNative(err)
	}
	result := sandbox.PodRestoreResult{
		RestoredContainers: make([]sandbox.RestoredContainer, 0, len(resp.GetContainers())),
	}
	for _, container := range resp.GetContainers() {
		result.RestoredContainers = append(result.RestoredContainers, sandbox.RestoredContainer{
			ID:                  container.GetID(),
			Name:                container.GetName(),
			TaskCheckpointImage: container.GetTaskCheckpointImage(),
		})
	}
	return result, nil
}

func restoreContainersToProto(containers []sandbox.PodRestoreContainer) []*api.ControllerRestoreContainer {
	result := make([]*api.ControllerRestoreContainer, 0, len(containers))
	for _, container := range containers {
		result = append(result, &api.ControllerRestoreContainer{
			ImageRef: container.ImageRef,
			ID:       container.ID,
			Name:     container.Name,
			Config:   typeurl.MarshalProto(container.Config),
		})
	}
	return result
}

// Backend support is checked for the selected runtime through Capabilities.
func (s *remoteCheckpointSandboxController) PodOperationCancellationSupported() bool { return true }

func (s *remoteCheckpointSandboxController) QuiesceCheckpoint(ctx context.Context, sandboxID, operationID string) error {
	_, err := s.checkpoint.QuiesceCheckpoint(ctx, &api.ControllerCancelOperationRequest{
		SandboxID: sandboxID, OperationID: operationID, Sandboxer: s.sandboxerName,
	})
	return errgrpc.ToNative(err)
}

func (s *remoteCheckpointSandboxController) QuiesceRestore(ctx context.Context, sandboxID, operationID string) error {
	_, err := s.checkpoint.QuiesceRestore(ctx, &api.ControllerCancelOperationRequest{
		SandboxID: sandboxID, OperationID: operationID, Sandboxer: s.sandboxerName,
	})
	return errgrpc.ToNative(err)
}

func (s *remoteCheckpointSandboxController) CancelCheckpoint(ctx context.Context, sandboxID, operationID string) error {
	_, err := s.checkpoint.CancelCheckpoint(ctx, &api.ControllerCancelOperationRequest{
		SandboxID: sandboxID, OperationID: operationID, Sandboxer: s.sandboxerName,
	})
	return errgrpc.ToNative(err)
}

func (s *remoteCheckpointSandboxController) CancelRestore(ctx context.Context, sandboxID, operationID string) error {
	_, err := s.checkpoint.CancelRestore(ctx, &api.ControllerCancelOperationRequest{
		SandboxID: sandboxID, OperationID: operationID, Sandboxer: s.sandboxerName,
	})
	return errgrpc.ToNative(err)
}

func (s *remoteCheckpointSandboxController) CheckpointCapabilities(ctx context.Context, runtime sandbox.RuntimeOpts, handler, sandboxID string) (sandbox.CheckpointCapabilities, error) {
	response, err := s.checkpoint.Capabilities(ctx, &api.ControllerCheckpointCapabilitiesRequest{
		Sandboxer: s.sandboxerName, RuntimeName: runtime.Name, RuntimeHandler: handler, SandboxID: sandboxID,
		RuntimeOptions: typeurl.MarshalProto(runtime.Options),
	})
	if err != nil {
		return sandbox.CheckpointCapabilities{}, errgrpc.ToNative(err)
	}
	return sandbox.CheckpointCapabilitiesFromProto(response.GetCapabilities()), nil
}

func (s *remoteSandboxController) Checkpoint(ctx context.Context, sandboxID string, opts sandbox.CheckpointOptions) (sandbox.CheckpointResult, error) {
	resp, err := s.client.Checkpoint(ctx, &api.ControllerCheckpointRequest{
		SandboxID:   sandboxID,
		Path:        opts.Path,
		Containers:  sandbox.CheckpointContainersToProto(opts.Containers),
		Annotations: opts.Annotations,
		Extensions:  sandbox.ExtensionsToProto(opts.Extensions),
		Sandboxer:   s.sandboxerName,
	})
	if err != nil {
		return sandbox.CheckpointResult{}, errgrpc.ToNative(err)
	}
	return sandbox.CheckpointResult{
		Annotations: resp.GetAnnotations(),
		Extensions:  sandbox.ExtensionsFromProto(resp.GetExtensions()),
	}, nil
}

func (s *remoteSandboxController) Restore(ctx context.Context, sandboxID string, opts sandbox.RestoreOptions) (sandbox.RestoreResult, error) {
	resp, err := s.client.Restore(ctx, &api.ControllerRestoreRequest{
		SandboxID:   sandboxID,
		Path:        opts.Path,
		Containers:  sandbox.RestoreContainersToProto(opts.Containers),
		Annotations: opts.Annotations,
		Extensions:  sandbox.ExtensionsToProto(opts.Extensions),
		Sandboxer:   s.sandboxerName,
	})
	if err != nil {
		return sandbox.RestoreResult{}, errgrpc.ToNative(err)
	}

	return sandbox.RestoreResult{
		ControllerInstance: sandbox.ControllerInstance{
			SandboxID: sandboxID,
			Pid:       resp.GetPid(),
			CreatedAt: resp.GetCreatedAt().AsTime(),
			Labels:    resp.GetLabels(),
			Address:   resp.GetAddress(),
			Version:   resp.GetVersion(),
			Spec:      resp.GetSpec(),
		},
		Extensions: sandbox.ExtensionsFromProto(resp.GetExtensions()),
	}, nil
}
