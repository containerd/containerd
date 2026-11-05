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
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"github.com/containerd/log"
	"github.com/containerd/plugin"
	"github.com/containerd/plugin/registry"
	imagespec "github.com/opencontainers/image-spec/specs-go/v1"

	eventtypes "github.com/containerd/containerd/api/events"
	containerd "github.com/containerd/containerd/v2/client"
	runtimev2 "github.com/containerd/containerd/v2/core/runtime/v2"
	"github.com/containerd/containerd/v2/core/sandbox"
	criconfig "github.com/containerd/containerd/v2/internal/cri/config"
	"github.com/containerd/containerd/v2/internal/cri/constants"
	"github.com/containerd/containerd/v2/internal/cri/server/events"
	"github.com/containerd/containerd/v2/internal/cri/server/podsandbox/types"
	ctrdutil "github.com/containerd/containerd/v2/internal/cri/util"
	osinterface "github.com/containerd/containerd/v2/pkg/os"
	"github.com/containerd/containerd/v2/pkg/protobuf"
	"github.com/containerd/containerd/v2/plugins"
	"github.com/containerd/containerd/v2/plugins/services/warning"
	"github.com/containerd/errdefs"
	"github.com/containerd/platforms"
)

func init() {
	registry.Register(&plugin.Registration{
		Type: plugins.PodSandboxPlugin,
		ID:   "podsandbox",
		Requires: []plugin.Type{
			plugins.EventPlugin,
			plugins.LeasePlugin,
			plugins.SandboxStorePlugin,
			plugins.TransferPlugin,
			plugins.CRIServicePlugin,
			plugins.ServicePlugin,
			plugins.ShimPlugin,
			plugins.WarningPlugin,
		},
		InitFn: func(ic *plugin.InitContext) (any, error) {
			client, err := containerd.New(
				"",
				containerd.WithDefaultNamespace(constants.K8sContainerdNamespace),
				containerd.WithDefaultPlatform(platforms.Default()),
				containerd.WithInMemoryServices(ic),
			)
			if err != nil {
				return nil, fmt.Errorf("unable to init client for podsandbox: %w", err)
			}

			// Get runtime service.
			criRuntimePlugin, err := ic.GetByID(plugins.CRIServicePlugin, "runtime")
			if err != nil {
				return nil, fmt.Errorf("unable to load CRI runtime service plugin dependency: %w", err)
			}

			// Get image service.
			criImagePlugin, err := ic.GetByID(plugins.CRIServicePlugin, "images")
			if err != nil {
				return nil, fmt.Errorf("unable to load CRI image service plugin dependency: %w", err)
			}

			warningPlugin, err := ic.GetSingle(plugins.WarningPlugin)
			if err != nil {
				return nil, fmt.Errorf("unable to load CRI warning service plugin dependency: %w", err)
			}

			shimPlugin, err := ic.GetSingle(plugins.ShimPlugin)
			if err != nil {
				return nil, fmt.Errorf("unable to load shim plugin dependency: %w", err)
			}
			shims, _ := shimPlugin.(checkpointShimManager)
			checkpointService, err := NewCheckpointService(CheckpointServiceOptions{
				Client:        client,
				RuntimeRoot:   filepath.Dir(ic.Properties[plugins.PropertyRootDir]),
				Shims:         shims,
				RootDir:       filepath.Join(ic.Properties[plugins.PropertyRootDir], "checkpoint"),
				ShimPath:      ctrdutil.ShimPath(shimPlugin),
				OperationsDir: filepath.Join(criRuntimePlugin.(interface{ Config() criconfig.Config }).Config().RootDir, "pod-operations"),
			})
			if err != nil {
				return nil, fmt.Errorf("unable to initialize Pod checkpoint controller: %w", err)
			}
			// A failed recovery must not keep CRI from starting. Markers that
			// could not be recovered are retried in the background.
			if err := checkpointService.Recover(ic.Context); err != nil {
				log.G(ic.Context).WithError(err).Error("Failed to recover interrupted Pod checkpoints; retrying in the background")
				checkpointService.RecoverInBackground()
			}

			c := Controller{
				client:         client,
				config:         criRuntimePlugin.(interface{ Config() criconfig.Config }).Config(),
				imageConfig:    criImagePlugin.(interface{ Config() criconfig.ImageConfig }).Config(),
				os:             osinterface.RealOS{},
				warningService: warningPlugin.(warning.Service),
				store:          NewStore(),
				checkpoint:     checkpointService,
			}

			// There is no need to subscribe to the exit event for the pause container,
			// as a dedicated goroutine already monitors the sandbox exit event.
			// The eventMonitor handles the backoff mechanism in case the pause container cleanup fails.
			c.eventMonitor = events.NewEventMonitor(
				&podSandboxEventHandler{
					controller: &c,
				},
			)
			c.eventMonitor.Start()
			return &c, nil
		},
	})
}

type checkpointShimManager interface {
	Get(context.Context, string) (runtimev2.ShimInstance, error)
}

type Controller struct {
	// config contains all configurations.
	config criconfig.Config
	// imageConfig contains CRI image configuration.
	imageConfig criconfig.ImageConfig
	// client is an instance of the containerd client
	client *containerd.Client
	// warningService is used to emit deprecation warnings.
	warningService warning.Service
	// os is an interface for all required os operations.
	os osinterface.OS
	// eventMonitor is the event monitor for podsandbox controller to handle sandbox task exit event
	// actually we only use it's backoff mechanism to make sure pause container is cleaned up.
	eventMonitor *events.EventMonitor

	store *Store

	checkpoint       *CheckpointService
	retirementMu     sync.RWMutex
	retireOperations func(context.Context, string) (bool, error)
}

var _ sandbox.Controller = (*Controller)(nil)
var _ sandbox.CheckpointController = (*Controller)(nil)

// Checkpoint delegates a Pod checkpoint to the configured sandbox-owned
// implementation.
func (c *Controller) CheckpointPod(ctx context.Context, sandboxID string, opts sandbox.PodCheckpointOptions) error {
	if c.checkpoint == nil {
		return errdefs.ErrNotImplemented
	}
	if err := c.checkpointRestoreEnabled(); err != nil {
		return err
	}
	return c.checkpoint.CheckpointPod(ctx, sandboxID, opts)
}

// checkpointRestoreEnabled applies the CRI runtime setting to callers of the
// sandbox controller API as well as to CRI requests.
func (c *Controller) checkpointRestoreEnabled() error {
	if !c.config.CheckpointRestoreEnabled() {
		return fmt.Errorf("checkpoint/restore support is disabled by configuration: %w", errdefs.ErrFailedPrecondition)
	}
	return nil
}

// Restore delegates a Pod restore to the controller-owned implementation.
func (c *Controller) PrepareRestoreContainers(ctx context.Context, sandboxID string, opts sandbox.PodRestoreOptions) (sandbox.PodRestoreResult, error) {
	if c.checkpoint == nil {
		return sandbox.PodRestoreResult{}, errdefs.ErrNotImplemented
	}
	if err := c.checkpointRestoreEnabled(); err != nil {
		return sandbox.PodRestoreResult{}, err
	}
	return c.checkpoint.PrepareRestoreContainers(ctx, sandboxID, opts)
}

func (c *Controller) Platform(_ctx context.Context, _sandboxID string) (imagespec.Platform, error) {
	return platforms.DefaultSpec(), nil
}

func (c *Controller) Wait(ctx context.Context, sandboxID string) (sandbox.ExitStatus, error) {
	podSandbox := c.store.Get(sandboxID)
	if podSandbox == nil {
		return sandbox.ExitStatus{}, fmt.Errorf("failed to get exit channel. %q", sandboxID)

	}
	exit, err := podSandbox.Wait(ctx)
	if err != nil {
		return sandbox.ExitStatus{}, fmt.Errorf("failed to wait pod sandbox, %w", err)
	}
	return sandbox.ExitStatus{
		ExitStatus: exit.ExitCode(),
		ExitedAt:   exit.ExitTime(),
	}, err

}

func (c *Controller) Update(
	ctx context.Context,
	sandboxID string,
	sandbox sandbox.Sandbox,
	fields ...string) error {
	return nil
}

func (c *Controller) waitSandboxExit(ctx context.Context, p *types.PodSandbox, exitCh <-chan containerd.ExitStatus) error {
	select {
	case e := <-exitCh:
		exitStatus, exitedAt, err := e.Result()
		if err != nil {
			log.G(ctx).WithError(err).Errorf("failed to get task exit status for %q", p.ID)
			exitStatus = unknownExitCode
			exitedAt = time.Now()
		}

		dctx := ctrdutil.NamespacedContext()
		dctx, dcancel := context.WithTimeout(dctx, handleEventTimeout)
		defer dcancel()

		event := &eventtypes.TaskExit{
			ID:          p.ID,
			ContainerID: p.ID,
			ExitStatus:  exitStatus,
			ExitedAt:    protobuf.ToTimestamp(exitedAt),
		}

		log.G(ctx).WithField("monitor_name", "podsandbox").
			Infof("received sandbox exit event %+v", event)

		if err := c.handleSandboxTaskExit(dctx, p, event); err != nil {
			log.G(ctx).WithError(err).Errorf("failed to handle sandbox exit event %+v", event)
			c.eventMonitor.Backoff(p.ID, event)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// handleSandboxTaskExit handles TaskExit event for sandbox.
func (c *Controller) handleSandboxTaskExit(ctx context.Context, sb *types.PodSandbox, e *eventtypes.TaskExit) error {
	c.retirementMu.RLock()
	retire := c.retireOperations
	c.retirementMu.RUnlock()
	if retire != nil {
		retain, err := retire(ctx, sb.ID)
		if err != nil {
			return err
		}
		if retain {
			// Normal stop still needs this exact native owner to acknowledge
			// destructive cancellation after application grace has completed.
			return sb.Exit(e.ExitStatus, protobuf.FromTimestamp(e.ExitedAt))
		}
	}

	// No stream attached to sandbox container.
	task, err := sb.Container.Task(ctx, nil)
	if err != nil {
		if !errdefs.IsNotFound(err) {
			return fmt.Errorf("failed to load task for sandbox: %w", err)
		}
	} else {
		// TODO(random-liu): [P1] This may block the loop, we may want to spawn a worker
		if _, err = task.Delete(ctx, WithNRISandboxDelete(sb.ID), containerd.WithProcessKill); err != nil {
			if !errdefs.IsNotFound(err) {
				return fmt.Errorf("failed to stop sandbox: %w", err)
			}
		}
	}
	if err := sb.Exit(e.ExitStatus, protobuf.FromTimestamp(e.ExitedAt)); err != nil {
		return err
	}
	return nil
}

// Cancellation remains available when admission is disabled by configuration.
func (c *Controller) CancelCheckpoint(ctx context.Context, sandboxID, operationID string) error {
	if c.checkpoint == nil {
		return errdefs.ErrNotImplemented
	}
	return c.checkpoint.CancelCheckpoint(ctx, sandboxID, operationID)
}
func (c *Controller) CancelRestore(ctx context.Context, sandboxID, operationID string) error {
	if c.checkpoint == nil {
		return errdefs.ErrNotImplemented
	}
	return c.checkpoint.CancelRestore(ctx, sandboxID, operationID)
}

// PodOperationCancellationSupported remains false until the selected backend
// implements durable fencing and joins shim-level restore work.
func (c *Controller) PodOperationCancellationSupported() bool { return false }

func (c *Controller) CheckpointCapabilities(ctx context.Context, selected sandbox.RuntimeOpts, handler, sandboxID string) (sandbox.CheckpointCapabilities, error) {
	if c.checkpoint == nil {
		return sandbox.CheckpointCapabilities{}, nil
	}
	return c.checkpoint.CheckpointCapabilities(ctx, selected, handler, sandboxID)
}

func (c *Controller) SetPodOperationRetirer(retire func(context.Context, string) (bool, error)) {
	c.retirementMu.Lock()
	defer c.retirementMu.Unlock()
	c.retireOperations = retire
}
func (c *Controller) QuiesceCheckpoint(ctx context.Context, sandboxID, operationID string) error {
	if c.checkpoint == nil {
		return errdefs.ErrNotImplemented
	}
	return c.checkpoint.QuiesceCheckpoint(ctx, sandboxID, operationID)
}
func (c *Controller) QuiesceRestore(ctx context.Context, sandboxID, operationID string) error {
	if c.checkpoint == nil {
		return errdefs.ErrNotImplemented
	}
	return c.checkpoint.QuiesceRestore(ctx, sandboxID, operationID)
}

func (c *Controller) Checkpoint(ctx context.Context, sandboxID string, opts sandbox.CheckpointOptions) (sandbox.CheckpointResult, error) {
	pod, err := sandbox.PodCheckpointFromOptions(opts)
	if err != nil {
		return sandbox.CheckpointResult{}, err
	}
	return sandbox.CheckpointResult{}, c.CheckpointPod(ctx, sandboxID, pod)
}

func (c *Controller) Restore(ctx context.Context, sandboxID string, opts sandbox.RestoreOptions) (sandbox.RestoreResult, error) {
	return sandbox.RestoreResult{}, fmt.Errorf("restore is not supported by the podsandbox controller: %w", errdefs.ErrNotImplemented)
}
