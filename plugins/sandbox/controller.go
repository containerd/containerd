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

package sandbox

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/containerd/errdefs"
	"github.com/containerd/errdefs/pkg/errgrpc"
	"github.com/containerd/log"
	"github.com/containerd/plugin"
	"github.com/containerd/plugin/registry"
	"github.com/containerd/ttrpc"
	"github.com/containerd/typeurl/v2"
	imagespec "github.com/opencontainers/image-spec/specs-go/v1"

	runtimeAPI "github.com/containerd/containerd/api/runtime/sandbox/v1"
	"github.com/containerd/containerd/api/types"

	"github.com/containerd/containerd/v2/core/events"
	"github.com/containerd/containerd/v2/core/events/exchange"
	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/core/runtime"
	v2 "github.com/containerd/containerd/v2/core/runtime/v2"
	"github.com/containerd/containerd/v2/core/sandbox"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/pkg/shim/podoperation"
	"github.com/containerd/containerd/v2/plugins"
)

func init() {
	registry.Register(&plugin.Registration{
		Type: plugins.SandboxControllerPlugin,
		ID:   "shim",
		Requires: []plugin.Type{
			plugins.ShimPlugin,
			plugins.EventPlugin,
		},
		InitFn: func(ic *plugin.InitContext) (any, error) {
			shimPlugin, err := ic.GetSingle(plugins.ShimPlugin)
			if err != nil {
				return nil, err
			}

			exchangePlugin, err := ic.GetByID(plugins.EventPlugin, "exchange")
			if err != nil {
				return nil, err
			}

			var (
				shims     = shimPlugin.(*v2.ShimManager)
				publisher = exchangePlugin.(*exchange.Exchange)
			)
			state := ic.Properties[plugins.PropertyStateDir]
			root := ic.Properties[plugins.PropertyRootDir]
			for _, d := range []string{root, state} {
				if err := os.MkdirAll(d, 0700); err != nil {
					return nil, err
				}
				// chmod is needed for upgrading from an older release that created the dir with 0o711
				if err := os.Chmod(d, 0o700); err != nil {
					return nil, err
				}
			}

			if err := shims.LoadExistingShims(ic.Context, state, root); err != nil {
				return nil, fmt.Errorf("failed to load existing shim sandboxes, %v", err)
			}

			c := &controllerLocal{
				root:      root,
				state:     state,
				shims:     shims,
				publisher: publisher,
			}
			return c, nil
		},
	})
}

type sandboxShims interface {
	Start(context.Context, string, *v2.Bundle, runtime.CreateOpts) (v2.ShimInstance, error)
	Get(context.Context, string) (v2.ShimInstance, error)
	Delete(context.Context, string) error
	RuntimeInfo(context.Context, *types.RuntimeRequest) (*types.RuntimeInfo, error)
}

type controllerLocal struct {
	root        string
	state       string
	shims       sandboxShims
	publisher   events.Publisher
	operationMu sync.Mutex
	operations  map[string]*podoperation.Manager
}

var _ sandbox.Controller = (*controllerLocal)(nil)
var _ sandbox.CheckpointController = (*controllerLocal)(nil)

func (c *controllerLocal) cleanupShim(ctx context.Context, sandboxID string, svc runtimeAPI.TTRPCSandboxService) {
	// The caller's context may be the reason Create or Start failed, canceled
	// or past its deadline; the cleanup must still run, so it keeps the values
	// of that context (namespace, logger) but not its cancellation, and each
	// step gets its own deadline instead.
	ctx = context.WithoutCancel(ctx)

	// Let the shim exit, then we can clean up the bundle after. The deadline
	// leaves room for the shim to stop what it runs for the sandbox, which
	// takes its own bounded wait. A closed connection means the shim exited
	// before answering, as for Shutdown.
	sctx, scancel := context.WithTimeout(ctx, 30*time.Second)
	_, sErr := svc.ShutdownSandbox(sctx, &runtimeAPI.ShutdownSandboxRequest{
		SandboxID: sandboxID,
	})
	scancel()
	if sErr != nil && !errors.Is(sErr, ttrpc.ErrClosed) {
		log.G(ctx).WithError(sErr).WithField("sandboxID", sandboxID).
			Error("failed to shutdown sandbox")
	}

	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	dErr := c.shims.Delete(ctx, sandboxID)
	if dErr != nil {
		log.G(ctx).WithError(dErr).WithField("sandboxID", sandboxID).
			Error("failed to delete shim")
	}
}

func (c *controllerLocal) Create(ctx context.Context, info sandbox.Sandbox, opts ...sandbox.CreateOpt) (retErr error) {
	var coptions sandbox.CreateOptions
	sandboxID := info.ID
	for _, opt := range opts {
		if err := opt(&coptions); err != nil {
			return err
		}
	}

	if coptions.PrepareRestore != nil {
		if err := sandbox.ValidateOperationID(coptions.PrepareRestore.OperationID); err != nil {
			return err
		}
	}
	ownedRestore := coptions.PrepareRestore != nil

	if prepare := coptions.PrepareRestore; prepare != nil && prepare.OperationID != "" {
		capabilities, err := c.CheckpointCapabilities(ctx, info.Runtime, prepare.RuntimeHandler, "")
		if err != nil {
			return err
		}
		if !capabilities.Restore || !capabilities.OperationCancellation || !capabilities.PrepareRestore || !capabilities.DeferredStart {
			return fmt.Errorf("runtime %q does not support prepared Pod restore with cancellation: %w", info.Runtime.Name, errdefs.ErrNotImplemented)
		}
		manager, err := c.operationManager(ctx)
		if err != nil {
			return err
		}
		operation := podoperation.Operation{Kind: podoperation.Restore, ID: prepare.OperationID}
		if err := manager.Bind(operation, sandboxID); err != nil {
			return err
		}
		_, finish, err := manager.Begin(ctx, operation, sandboxID, "create")
		if err != nil {
			return err
		}
		defer func() { retErr = errors.Join(retErr, finish(retErr)) }()
	}

	if _, err := c.shims.Get(ctx, sandboxID); err == nil {
		return fmt.Errorf("sandbox %s already running: %w", sandboxID, errdefs.ErrAlreadyExists)
	}

	bundle, err := v2.NewBundle(ctx, c.root, c.state, sandboxID, info.Spec)
	if err != nil {
		return err
	}
	defer func() {
		if retErr != nil && !ownedRestore {
			bundle.Delete()
		}
	}()

	// The shim manager accepts an absolute binary path in place of a
	// runtime name.
	runtimeName := info.Runtime.Name
	if coptions.RuntimePath != "" {
		runtimeName = coptions.RuntimePath
	}
	shim, err := c.shims.Start(ctx, sandboxID, bundle, runtime.CreateOpts{
		Spec:           info.Spec,
		RuntimeOptions: info.Runtime.Options,
		Runtime:        runtimeName,
		TaskOptions:    nil,
	})
	if err != nil {
		return fmt.Errorf("failed to start new shim for sandbox %s: %w", sandboxID, err)
	}

	svc, err := sandbox.NewClient(shim.Client())
	if err != nil {
		return err
	}

	if prepare := coptions.PrepareRestore; prepare != nil && prepare.OperationID != "" {
		// Keep the admitted operation's shim until cancellation can persist
		// its fence, including when capability negotiation fails before create.
		checkpoint, err := sandbox.NewCheckpointClient(shim.Client())
		if err != nil {
			return err
		}
		response, err := checkpoint.Capabilities(ctx, &runtimeAPI.CheckpointCapabilitiesRequest{
			RuntimeName: info.Runtime.Name, RuntimeHandler: prepare.RuntimeHandler, RuntimeOptions: typeurl.MarshalProto(info.Runtime.Options),
		})
		capabilities := sandbox.CheckpointCapabilitiesFromProto(response.GetCapabilities())
		if err != nil || !capabilities.Restore || !capabilities.PrepareRestore || !capabilities.OperationCancellation || !capabilities.DeferredStart {
			if err != nil {
				return errgrpc.ToNative(err)
			}
			return fmt.Errorf("sandbox shim cannot prepare Pod restore: %w", errdefs.ErrNotImplemented)
		}
	}

	req := createSandboxRequest(sandboxID, shim.Bundle(), coptions)
	if _, err := svc.CreateSandbox(ctx, req); err != nil {
		// A lost response can leave VM restore using the bundle. The operation
		// owner must confirm cancellation before deleting either resource.
		if !ownedRestore {
			c.cleanupShim(ctx, sandboxID, svc)
		}
		return fmt.Errorf("failed to create sandbox %s: %w", sandboxID, errgrpc.ToNative(err))
	}

	return nil
}

func createSandboxRequest(sandboxID, bundlePath string, options sandbox.CreateOptions) *runtimeAPI.CreateSandboxRequest {
	req := &runtimeAPI.CreateSandboxRequest{
		SandboxID:   sandboxID,
		BundlePath:  bundlePath,
		Rootfs:      mount.ToProto(options.Rootfs),
		Options:     typeurl.MarshalProto(options.Options),
		NetnsPath:   options.NetNSPath,
		Annotations: options.Annotations,
	}
	req.PrepareRestore = options.PrepareRestore.ToProto()
	return req
}

func (c *controllerLocal) Start(ctx context.Context, sandboxID string) (sandbox.ControllerInstance, error) {
	manager, err := c.operationManager(ctx)
	if err != nil {
		return sandbox.ControllerInstance{}, err
	}
	if _, owned := manager.Owner(sandboxID); owned {
		return sandbox.ControllerInstance{}, fmt.Errorf("sandbox %q requires RestoreSandbox: %w", sandboxID, errdefs.ErrFailedPrecondition)
	}

	shim, err := c.shims.Get(ctx, sandboxID)
	if err != nil {
		return sandbox.ControllerInstance{}, fmt.Errorf("unable to find sandbox %q", sandboxID)
	}

	svc, err := sandbox.NewClient(shim.Client())
	if err != nil {
		return sandbox.ControllerInstance{}, err
	}

	resp, err := svc.StartSandbox(ctx, &runtimeAPI.StartSandboxRequest{SandboxID: sandboxID})
	if err != nil {
		c.cleanupShim(ctx, sandboxID, svc)
		return sandbox.ControllerInstance{}, fmt.Errorf("failed to start sandbox %s: %w", sandboxID, errgrpc.ToNative(err))
	}
	address, version := shim.Endpoint()
	return sandbox.ControllerInstance{
		SandboxID: sandboxID,
		Pid:       resp.GetPid(),
		Address:   address,
		Version:   uint32(version),
		CreatedAt: resp.GetCreatedAt().AsTime(),
		Spec:      resp.GetSpec(),
	}, nil
}

func (c *controllerLocal) Platform(ctx context.Context, sandboxID string) (imagespec.Platform, error) {
	svc, err := c.getSandbox(ctx, sandboxID)
	if err != nil {
		return imagespec.Platform{}, err
	}

	response, err := svc.Platform(ctx, &runtimeAPI.PlatformRequest{SandboxID: sandboxID})
	if err != nil {
		return imagespec.Platform{}, fmt.Errorf("failed to get sandbox platform: %w", errgrpc.ToNative(err))
	}

	var platform imagespec.Platform
	if p := response.GetPlatform(); p != nil {
		platform.OS = p.OS
		platform.Architecture = p.Architecture
		platform.Variant = p.Variant
	}
	return platform, nil
}

func (c *controllerLocal) Stop(ctx context.Context, sandboxID string, opts ...sandbox.StopOpt) error {
	var soptions sandbox.StopOptions
	for _, opt := range opts {
		opt(&soptions)
	}
	req := &runtimeAPI.StopSandboxRequest{SandboxID: sandboxID}
	if soptions.Timeout != nil {
		req.TimeoutSecs = uint32(soptions.Timeout.Seconds())
	}

	svc, err := c.getSandbox(ctx, sandboxID)
	if errdefs.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}

	if _, err := svc.StopSandbox(ctx, req); err != nil {
		err = errgrpc.ToNative(err)
		if !errdefs.IsNotFound(err) && !errdefs.IsUnavailable(err) {
			return fmt.Errorf("failed to stop sandbox: %w", err)
		}
	}

	return nil
}

func (c *controllerLocal) Shutdown(ctx context.Context, sandboxID string) error {
	svc, err := c.getSandbox(ctx, sandboxID)
	if err != nil {
		return err
	}

	// A shim may exit as soon as it has shut its sandbox down, before the
	// response is read; a closed connection means the shutdown happened, as
	// for the task Shutdown RPC.
	_, err = svc.ShutdownSandbox(ctx, &runtimeAPI.ShutdownSandboxRequest{SandboxID: sandboxID})
	if err != nil && !errors.Is(err, ttrpc.ErrClosed) {
		return fmt.Errorf("failed to shutdown sandbox: %w", errgrpc.ToNative(err))
	}

	if err := c.shims.Delete(ctx, sandboxID); err != nil {
		return fmt.Errorf("failed to delete sandbox shim: %w", err)
	}

	return nil
}

func (c *controllerLocal) Wait(ctx context.Context, sandboxID string) (sandbox.ExitStatus, error) {
	svc, err := c.getSandbox(ctx, sandboxID)
	if err != nil {
		return sandbox.ExitStatus{}, err
	}

	resp, err := svc.WaitSandbox(ctx, &runtimeAPI.WaitSandboxRequest{
		SandboxID: sandboxID,
	})

	if err != nil {
		return sandbox.ExitStatus{}, fmt.Errorf("failed to wait sandbox %s: %w", sandboxID, errgrpc.ToNative(err))
	}

	return sandbox.ExitStatus{
		ExitStatus: resp.GetExitStatus(),
		ExitedAt:   resp.GetExitedAt().AsTime(),
	}, nil
}

func (c *controllerLocal) Status(ctx context.Context, sandboxID string, verbose bool) (sandbox.ControllerStatus, error) {
	svc, err := c.getSandbox(ctx, sandboxID)
	if errdefs.IsNotFound(err) {
		return sandbox.ControllerStatus{
			SandboxID: sandboxID,
			ExitedAt:  time.Now(),
		}, nil
	}
	if err != nil {
		return sandbox.ControllerStatus{}, err
	}

	resp, err := svc.SandboxStatus(ctx, &runtimeAPI.SandboxStatusRequest{
		SandboxID: sandboxID,
		Verbose:   verbose,
	})
	if err != nil {
		return sandbox.ControllerStatus{}, fmt.Errorf("failed to query sandbox %s status: %w", sandboxID, err)
	}

	shim, err := c.shims.Get(ctx, sandboxID)
	if err != nil {
		return sandbox.ControllerStatus{}, fmt.Errorf("unable to find sandbox %q", sandboxID)
	}
	address, version := shim.Endpoint()

	return sandbox.ControllerStatus{
		SandboxID: resp.GetSandboxID(),
		Pid:       resp.GetPid(),
		State:     resp.GetState(),
		Info:      resp.GetInfo(),
		CreatedAt: resp.GetCreatedAt().AsTime(),
		ExitedAt:  resp.GetExitedAt().AsTime(),
		Extra:     resp.GetExtra(),
		Address:   address,
		Version:   uint32(version),
	}, nil
}

func (c *controllerLocal) Metrics(ctx context.Context, sandboxID string) (*types.Metric, error) {
	sb, err := c.getSandbox(ctx, sandboxID)
	if err != nil {
		return nil, err
	}
	req := &runtimeAPI.SandboxMetricsRequest{SandboxID: sandboxID}
	resp, err := sb.SandboxMetrics(ctx, req)
	if err != nil {
		return nil, errgrpc.ToNative(err)
	}
	return resp.Metrics, nil
}

func (c *controllerLocal) Update(
	ctx context.Context,
	sandboxID string,
	sb sandbox.Sandbox,
	fields ...string) error {
	svc, err := c.getSandbox(ctx, sandboxID)
	if err != nil {
		return err
	}

	req := &runtimeAPI.UpdateSandboxRequest{
		SandboxID: sandboxID,
		Sandbox:   sandbox.ToProto(&sb),
		Fields:    fields,
	}

	// Shims are not required to implement UpdateSandbox, in which case ttrpc
	// answers with an unimplemented error that callers are expected to tolerate.
	if _, err := svc.UpdateSandbox(ctx, req); err != nil {
		return fmt.Errorf("failed to update sandbox %s: %w", sandboxID, errgrpc.ToNative(err))
	}

	return nil
}

func (c *controllerLocal) CheckpointPod(ctx context.Context, id string, opts sandbox.PodCheckpointOptions) error {
	generic, err := opts.SandboxOptions()
	if err != nil {
		return err
	}
	_, err = c.Checkpoint(ctx, id, generic)
	return err
}

// Native runtimes restore containers through RestoreSandbox.
func (c *controllerLocal) PrepareRestoreContainers(context.Context, string, sandbox.PodRestoreOptions) (sandbox.PodRestoreResult, error) {
	return sandbox.PodRestoreResult{}, errdefs.ErrNotImplemented
}

func (c *controllerLocal) getSandbox(ctx context.Context, id string) (runtimeAPI.TTRPCSandboxService, error) {
	shim, err := c.shims.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	return sandbox.NewClient(shim.Client())
}

func (c *controllerLocal) getCheckpointService(ctx context.Context, id string) (runtimeAPI.TTRPCCheckpointService, error) {
	shim, err := c.shims.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	return sandbox.NewCheckpointClient(shim.Client())
}

func (c *controllerLocal) operationManager(ctx context.Context) (*podoperation.Manager, error) {
	namespace, err := namespaces.NamespaceRequired(ctx)
	if err != nil {
		return nil, err
	}
	c.operationMu.Lock()
	defer c.operationMu.Unlock()
	if manager := c.operations[namespace]; manager != nil {
		return manager, nil
	}
	// Namespace values never become path components. Fences live outside bundles
	// so deleting an abandoned sandbox cannot permit a delayed CreateSandbox.
	directory := filepath.Join(c.root, "pod-operations", fmt.Sprintf("%x", sha256.Sum256([]byte(namespace))))
	manager, err := podoperation.NewManager(directory)
	if err != nil {
		return nil, err
	}
	if c.operations == nil {
		c.operations = make(map[string]*podoperation.Manager)
	}
	c.operations[namespace] = manager
	return manager, nil
}

func (c *controllerLocal) PodOperationCancellationSupported() bool { return true }

func (c *controllerLocal) CheckpointCapabilities(ctx context.Context, runtime sandbox.RuntimeOpts, _, sandboxID string) (sandbox.CheckpointCapabilities, error) {
	info, err := c.shims.RuntimeInfo(ctx, &types.RuntimeRequest{RuntimePath: runtime.Name, Options: typeurl.MarshalProto(runtime.Options)})
	if err != nil {
		return sandbox.CheckpointCapabilities{}, err
	}
	capabilities := sandbox.CheckpointCapabilitiesFromProto(info.GetSandboxCheckpointCapabilities())
	if sandboxID != "" && capabilities.Checkpoint && capabilities.CheckpointStorageIsolation {
		svc, err := c.getCheckpointService(ctx, sandboxID)
		if err != nil {
			return sandbox.CheckpointCapabilities{}, err
		}
		if err := requireShimCheckpointCapabilities(ctx, svc, false); err != nil {
			return sandbox.CheckpointCapabilities{}, err
		}
	}
	return capabilities, nil
}

func (c *controllerLocal) finishOperation(ctx context.Context, sandboxID, operationID, kind string, quiesce bool) error {
	manager, err := c.operationManager(ctx)
	if err != nil {
		return err
	}
	operation := podoperation.Operation{Kind: kind, ID: operationID}
	if sandboxID != "" {
		if err := manager.Bind(operation, sandboxID); err != nil {
			return err
		}
	}
	targets, settled, err := manager.Fence(operation)
	if err != nil {
		return err
	}
	if settled || (quiesce && manager.IsQuiesced(operation)) {
		return nil
	}
	if len(targets) == 0 {
		if quiesce {
			return manager.Quiesce(operation)
		}
		return manager.Settle(operation)
	}
	for _, target := range targets {
		if target != sandboxID {
			return fmt.Errorf("pod operation belongs to another sandbox: %w", errdefs.ErrInvalidArgument)
		}
	}
	// A lower abort may be required for the active RPC to return. Send it
	// before joining local calls; preserve their cancellable transport context.
	var service runtimeAPI.TTRPCCheckpointService
	for {
		service, err = c.getCheckpointService(ctx, sandboxID)
		if err == nil {
			break
		}
		_, active, _ := manager.Status(operation)
		if !active || !errdefs.IsNotFound(err) {
			return fmt.Errorf("cannot confirm backend completion for sandbox %q: %w", sandboxID, err)
		}
		// Creation has been admitted but its shim may not be registered yet.
		// The durable controller fence prevents a later request from replacing it.
		timer := time.NewTimer(10 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	request := &runtimeAPI.CancelOperationRequest{SandboxID: sandboxID, OperationID: operationID}
	if quiesce && kind == podoperation.Restore {
		_, err = service.QuiesceRestore(ctx, request)
	} else if quiesce {
		_, err = service.QuiesceCheckpoint(ctx, request)
	} else if kind == podoperation.Restore {
		_, err = service.CancelRestore(ctx, request)
	} else {
		_, err = service.CancelCheckpoint(ctx, request)
	}
	if err != nil {
		return errgrpc.ToNative(err)
	}
	if _, _, err := manager.FenceAndWaitForRecovery(ctx, operation); err != nil {
		return err
	}
	if quiesce {
		return manager.QuiesceAfterRecovery(operation)
	}
	return manager.SettleAfterRecovery(operation)
}

func (c *controllerLocal) CancelCheckpoint(ctx context.Context, sandboxID, operationID string) error {
	return c.finishOperation(ctx, sandboxID, operationID, podoperation.Checkpoint, false)
}

func (c *controllerLocal) CancelRestore(ctx context.Context, sandboxID, operationID string) error {
	return c.finishOperation(ctx, sandboxID, operationID, podoperation.Restore, false)
}

func (c *controllerLocal) QuiesceCheckpoint(ctx context.Context, sandboxID, operationID string) error {
	return c.finishOperation(ctx, sandboxID, operationID, podoperation.Checkpoint, true)
}

func (c *controllerLocal) QuiesceRestore(ctx context.Context, sandboxID, operationID string) error {
	return c.finishOperation(ctx, sandboxID, operationID, podoperation.Restore, true)
}

func requireShimCheckpointCapabilities(ctx context.Context, service runtimeAPI.TTRPCCheckpointService, restore bool) error {
	response, err := service.Capabilities(ctx, &runtimeAPI.CheckpointCapabilitiesRequest{})
	if err != nil {
		return errgrpc.ToNative(err)
	}
	capabilities := sandbox.CheckpointCapabilitiesFromProto(response.GetCapabilities())
	supported := capabilities.Checkpoint && capabilities.OperationCancellation && capabilities.CheckpointStorageIsolation
	if restore {
		supported = capabilities.Restore && capabilities.OperationCancellation && capabilities.PrepareRestore && capabilities.DeferredStart
	}
	if !supported {
		return fmt.Errorf("running sandbox shim lacks the requested Pod checkpoint capability: %w", errdefs.ErrNotImplemented)
	}
	return nil
}

func (c *controllerLocal) Checkpoint(ctx context.Context, sandboxID string, opts sandbox.CheckpointOptions) (_ sandbox.CheckpointResult, retErr error) {
	svc, err := c.getSandbox(ctx, sandboxID)
	if err != nil {
		return sandbox.CheckpointResult{}, err
	}

	if _, ok := opts.Extensions[sandbox.PodCheckpointExtension]; ok {
		pod, err := sandbox.PodCheckpointFromOptions(opts)
		if err != nil {
			return sandbox.CheckpointResult{}, err
		}
		service, err := c.getCheckpointService(ctx, sandboxID)
		if err != nil {
			return sandbox.CheckpointResult{}, err
		}
		if err := requireShimCheckpointCapabilities(ctx, service, false); err != nil {
			return sandbox.CheckpointResult{}, err
		}
		manager, err := c.operationManager(ctx)
		if err != nil {
			return sandbox.CheckpointResult{}, err
		}
		operation := podoperation.Operation{Kind: podoperation.Checkpoint, ID: pod.OperationID}
		if err := manager.Bind(operation, sandboxID); err != nil {
			return sandbox.CheckpointResult{}, err
		}
		_, finish, err := manager.Begin(ctx, operation, sandboxID, "checkpoint")
		if err != nil {
			return sandbox.CheckpointResult{}, err
		}
		defer func() { retErr = errors.Join(retErr, finish(retErr)) }()
	}
	resp, err := svc.CheckpointSandbox(ctx, &runtimeAPI.CheckpointSandboxRequest{
		SandboxID:   sandboxID,
		Path:        opts.Path,
		Containers:  sandbox.CheckpointContainersToProto(opts.Containers),
		Annotations: opts.Annotations,
		Extensions:  sandbox.ExtensionsToProto(opts.Extensions),
	})
	if err != nil {
		return sandbox.CheckpointResult{}, fmt.Errorf("failed to checkpoint sandbox %s: %w", sandboxID, errgrpc.ToNative(err))
	}

	return sandbox.CheckpointResult{
		Annotations: resp.GetAnnotations(),
		Extensions:  sandbox.ExtensionsFromProto(resp.GetExtensions()),
	}, nil
}

func (c *controllerLocal) Restore(ctx context.Context, sandboxID string, opts sandbox.RestoreOptions) (_ sandbox.RestoreResult, retErr error) {
	shim, err := c.shims.Get(ctx, sandboxID)
	if err != nil {
		return sandbox.RestoreResult{}, err
	}

	svc, err := sandbox.NewClient(shim.Client())
	if err != nil {
		return sandbox.RestoreResult{}, err
	}

	manager, err := c.operationManager(ctx)
	if err != nil {
		return sandbox.RestoreResult{}, err
	}
	owner, owned := manager.Owner(sandboxID)
	extension, hasMetadata := opts.Extensions[sandbox.PodRestoreExtension]
	if hasMetadata != owned {
		return sandbox.RestoreResult{}, fmt.Errorf("sandbox %q has no matching Pod restore request: %w", sandboxID, errdefs.ErrFailedPrecondition)
	}
	if owned {
		metadata := new(types.SandboxPrepareRestoreOptions)
		encoded := typeurl.MarshalProto(extension)
		if encoded == nil {
			return sandbox.RestoreResult{}, fmt.Errorf("missing Pod restore metadata: %w", errdefs.ErrInvalidArgument)
		}
		if err := encoded.UnmarshalTo(metadata); err != nil {
			return sandbox.RestoreResult{}, fmt.Errorf("invalid Pod restore metadata: %v: %w", err, errdefs.ErrInvalidArgument)
		}
		if metadata.OperationID != owner.ID {
			return sandbox.RestoreResult{}, fmt.Errorf("sandbox %q belongs to a different Pod restore: %w", sandboxID, errdefs.ErrFailedPrecondition)
		}
		_, finish, err := manager.Begin(ctx, owner, sandboxID, "restore")
		if err != nil {
			return sandbox.RestoreResult{}, err
		}
		defer func() { retErr = errors.Join(retErr, finish(retErr)) }()
	}

	resp, err := svc.RestoreSandbox(ctx, &runtimeAPI.RestoreSandboxRequest{
		SandboxID:   sandboxID,
		Path:        opts.Path,
		Containers:  sandbox.RestoreContainersToProto(opts.Containers),
		Annotations: opts.Annotations,
		Extensions:  sandbox.ExtensionsToProto(opts.Extensions),
	})
	if err != nil {
		err = errgrpc.ToNative(err)
		// A shim that does not implement RestoreSandbox has not touched the
		// sandbox, so the caller can still Start it.
		if !owned && !errdefs.IsNotImplemented(err) {
			c.cleanupShim(ctx, sandboxID, svc)
		}
		return sandbox.RestoreResult{}, fmt.Errorf("failed to restore sandbox %s: %w", sandboxID, err)
	}
	address, version := shim.Endpoint()
	return sandbox.RestoreResult{
		ControllerInstance: sandbox.ControllerInstance{
			SandboxID: sandboxID,
			Pid:       resp.GetPid(),
			Address:   address,
			Version:   uint32(version),
			CreatedAt: resp.GetCreatedAt().AsTime(),
			Spec:      resp.GetSpec(),
		},
		Extensions: sandbox.ExtensionsFromProto(resp.GetExtensions()),
	}, nil
}
