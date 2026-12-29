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
	"fmt"
	"path/filepath"
	"time"

	"github.com/containerd/containerd/api/types"
	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/errdefs"
	"github.com/containerd/typeurl/v2"
	imagespec "github.com/opencontainers/image-spec/specs-go/v1"
)

type CreateOptions struct {
	Rootfs []mount.Mount
	// Options are used to pass arbitrary options to the shim when creating a new sandbox.
	// CRI will use this to pass PodSandboxConfig.
	// Don't confuse this with Runtime options, which are passed at shim instance start
	// to setup global shim configuration.
	Options     typeurl.Any
	NetNSPath   string
	Annotations map[string]string
	// RuntimePath is an absolute path to the shim binary to start for the
	// sandbox instead of resolving it from the runtime name, the same way a
	// task can be created with a runtime path.
	RuntimePath string
}

type CreateOpt func(*CreateOptions) error

// WithRuntimePath starts the sandbox with the shim binary at the given
// absolute path instead of the one resolved from the runtime name. An empty
// path keeps the runtime name; a relative one is rejected, since the shim
// manager would take it for a runtime name.
func WithRuntimePath(path string) CreateOpt {
	return func(co *CreateOptions) error {
		if path != "" && !filepath.IsAbs(path) {
			return fmt.Errorf("runtime path %q is not absolute: %w", path, errdefs.ErrInvalidArgument)
		}
		co.RuntimePath = path
		return nil
	}
}

// WithRootFS is used to create a sandbox with the provided rootfs mount
func WithRootFS(m []mount.Mount) CreateOpt {
	return func(co *CreateOptions) error {
		co.Rootfs = m
		return nil
	}
}

// WithOptions allows passing arbitrary options when creating a new sandbox.
func WithOptions(options any) CreateOpt {
	return func(co *CreateOptions) error {
		var err error
		co.Options, err = typeurl.MarshalAny(options)
		if err != nil {
			return fmt.Errorf("failed to marshal sandbox options: %w", err)
		}

		return nil
	}
}

// WithNetNSPath used to assign network namespace path of a sandbox.
func WithNetNSPath(netNSPath string) CreateOpt {
	return func(co *CreateOptions) error {
		co.NetNSPath = netNSPath
		return nil
	}
}

// WithAnnotations sets the provided annotations for sandbox creation.
func WithAnnotations(annotations map[string]string) CreateOpt {
	return func(co *CreateOptions) error {
		co.Annotations = annotations
		return nil
	}
}

type StopOptions struct {
	Timeout *time.Duration
}

type StopOpt func(*StopOptions)

func WithTimeout(timeout time.Duration) StopOpt {
	return func(so *StopOptions) {
		so.Timeout = &timeout
	}
}

// CheckpointContainer selects a container to include in a checkpoint.
type CheckpointContainer struct {
	// ID is the ID of the container in the sandbox. IDs are not kept across
	// checkpoint and restore.
	ID string
	// Name is the stable name of the container. The checkpoint records it,
	// and RestoreContainer.Name must match it on restore.
	Name string
}

// CheckpointOptions are the parameters of Controller.Checkpoint.
type CheckpointOptions struct {
	// Path is an existing, empty local directory. The controller writes the
	// checkpoint to this directory.
	Path string
	// Containers are the containers to include in the checkpoint.
	Containers []CheckpointContainer
	// Annotations are additional key-value options for the checkpoint.
	Annotations map[string]string
	// Extensions are optional features, keyed by a unique name.
	Extensions map[string]typeurl.Any
	// Stop ends the sandbox with the checkpoint. The containers do not run
	// again after their state is saved: the controller terminates them
	// without a grace period and reports their exits as usual. The sandbox
	// is then in the state it has after Controller.Stop, and the caller
	// still calls Controller.Shutdown. When false, the sandbox and its
	// containers keep running after the checkpoint.
	//
	// If the state cannot be saved, the controller keeps the sandbox running
	// when it can. If the state is saved but the sandbox cannot be stopped,
	// the controller returns an error.
	Stop bool
}

// CheckpointResult is the result of Controller.Checkpoint.
type CheckpointResult struct {
	// Annotations are additional key-value data about the checkpoint.
	Annotations map[string]string
}

// RestoreContainer maps a container in a checkpoint to a container in the
// restored sandbox.
type RestoreContainer struct {
	// ID is the ID of the container in the restored sandbox. It can be
	// different from the ID at checkpoint time.
	ID string
	// Name is the stable name of the container. It must match the name of a
	// container in the checkpoint.
	Name string
}

// RestoreOptions are the parameters of Controller.Restore.
type RestoreOptions struct {
	// Path is a directory that Controller.Checkpoint wrote. The checkpoint
	// can come from a different sandbox.
	Path string
	// Containers are the containers to restore into the sandbox. Their names
	// must be the same set as the container names in the checkpoint.
	Containers []RestoreContainer
	// Annotations are additional key-value options for the restore.
	Annotations map[string]string
	// Extensions are optional features, keyed by a unique name.
	Extensions map[string]typeurl.Any
}

// Controller is an interface to manage sandboxes at runtime.
// When running in sandbox mode, shim expected to implement `SandboxService`.
// Shim lifetimes are now managed manually via sandbox API by the containerd's client.
type Controller interface {
	// Create is used to initialize sandbox environment. (mounts, any)
	Create(ctx context.Context, sandboxInfo Sandbox, opts ...CreateOpt) error
	// Start will start previously created sandbox.
	Start(ctx context.Context, sandboxID string) (ControllerInstance, error)
	// Platform returns target sandbox OS that will be used by Controller.
	// containerd will rely on this to generate proper OCI spec.
	Platform(_ctx context.Context, _sandboxID string) (imagespec.Platform, error)
	// Stop will stop sandbox instance
	Stop(ctx context.Context, sandboxID string, opts ...StopOpt) error
	// Wait blocks until sandbox process exits.
	Wait(ctx context.Context, sandboxID string) (ExitStatus, error)
	// Status will query sandbox process status. It is heavier than Ping call and must be used whenever you need to
	// gather metadata about current sandbox state (status, uptime, resource use, etc).
	Status(ctx context.Context, sandboxID string, verbose bool) (ControllerStatus, error)
	// Shutdown deletes and cleans all tasks and sandbox instance.
	// It can be called more than once for the same sandbox. A repeated call must
	// succeed or return ErrNotFound.
	Shutdown(ctx context.Context, sandboxID string) error
	// Metrics queries the sandbox for metrics.
	Metrics(ctx context.Context, sandboxID string) (*types.Metric, error)
	// Update changes a part of sandbox, such as extensions/annotations/labels/spec of
	// Sandbox object, controllers may have to update the running sandbox according to the changes.
	Update(ctx context.Context, sandboxID string, sandbox Sandbox, fields ...string) error
	// Checkpoint saves the state of a started sandbox and the selected
	// containers to a directory. The sandbox keeps running after the
	// checkpoint, unless CheckpointOptions.Stop is set. Controllers that do
	// not support checkpoints return errdefs.ErrNotImplemented.
	//
	// Success means that the checkpoint is complete and, with
	// CheckpointOptions.Stop, that the sandbox is stopped. After any error,
	// including a timeout or a lost connection, the directory does not hold a
	// usable checkpoint. The caller then calls Status. If the sandbox is ready,
	// the caller can retry the whole checkpoint with a new directory. If it
	// is not ready or not found, the caller calls Shutdown.
	//
	// If a failed checkpoint ended the sandbox or any of its containers, the
	// controller stops the sandbox and returns errdefs.ErrInternal. Status then
	// reports the sandbox as not ready, even if the stop did not complete.
	//
	// A controller runs one checkpoint of a sandbox at a time. While one is in
	// progress, for example after its caller timed out, the controller returns
	// errdefs.ErrFailedPrecondition for another.
	Checkpoint(ctx context.Context, sandboxID string, opts CheckpointOptions) (CheckpointResult, error)
	// Restore starts a created sandbox from a checkpoint. It is called in place
	// of Start. The checkpoint can come from a different sandbox. Controllers
	// that do not support checkpoints return errdefs.ErrNotImplemented.
	Restore(ctx context.Context, sandboxID string, opts RestoreOptions) (ControllerInstance, error)
}

type ControllerInstance struct {
	SandboxID string
	Pid       uint32
	CreatedAt time.Time
	Address   string
	Version   uint32
	Labels    map[string]string
	Spec      typeurl.Any
	// Attachments are the sandbox-level mounts and namespaces the controller
	// reports on Start and Restore.
	Attachments *types.SandboxAttachments
}

type ExitStatus struct {
	ExitStatus uint32
	ExitedAt   time.Time
}

type ControllerStatus struct {
	SandboxID string
	Pid       uint32
	State     string
	Info      map[string]string
	CreatedAt time.Time
	ExitedAt  time.Time
	Extra     typeurl.Any
	Address   string
	Version   uint32
}
