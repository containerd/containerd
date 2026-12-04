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
	"maps"
	"path/filepath"
	"time"

	"github.com/containerd/containerd/api/types"
	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/errdefs"
	"github.com/containerd/typeurl/v2"
	imagespec "github.com/opencontainers/image-spec/specs-go/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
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
	RuntimePath    string
	PrepareRestore *PrepareRestoreOptions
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

// PrepareRestoreOptions identifies a restore before destination container IDs
// exist. A controller must retain the execution fence until each task is adopted
// and explicitly started through the ordinary task lifecycle.
type PrepareRestoreOptions struct {
	OperationID    string
	CheckpointPath string
	Options        map[string]string
	SandboxConfig  typeurl.Any
	Containers     []PodRestoreContainer
	RuntimeHandler string
}

// WithPrepareRestore keeps restore intent separate from ordinary runtime options.
// Copy the data because sandbox creation can outlive its caller's request.
func WithPrepareRestore(options PrepareRestoreOptions) CreateOpt {
	return func(co *CreateOptions) error {
		if err := ValidateOperationID(options.OperationID); err != nil {
			return err
		}
		copied := options
		copied.Options = maps.Clone(options.Options)
		copied.SandboxConfig = cloneAny(options.SandboxConfig)
		containers := make([]PodRestoreContainer, len(options.Containers))
		for i, container := range options.Containers {
			if container.ID != "" {
				return fmt.Errorf("restore preparation includes an allocated container ID for %q: %w", container.Name, errdefs.ErrInvalidArgument)
			}
			containers[i] = PodRestoreContainer{Name: container.Name, Config: cloneAny(container.Config), ImageRef: container.ImageRef}
		}
		copied.Containers = containers
		co.PrepareRestore = &copied
		return nil
	}
}

func cloneAny(value typeurl.Any) typeurl.Any {
	if value == nil {
		return nil
	}
	encoded := typeurl.MarshalProto(value)
	if encoded == nil {
		return nil
	}
	return proto.Clone(encoded).(*anypb.Any)
}

func (o *PrepareRestoreOptions) ToProto() *types.SandboxPrepareRestoreOptions {
	if o == nil {
		return nil
	}
	result := &types.SandboxPrepareRestoreOptions{
		OperationID: o.OperationID, CheckpointPath: o.CheckpointPath,
		Options: maps.Clone(o.Options), SandboxConfig: typeurl.MarshalProto(cloneAny(o.SandboxConfig)),
		RuntimeHandler: o.RuntimeHandler,
	}
	for _, container := range o.Containers {
		result.Containers = append(result.Containers, &types.SandboxRestoreContainer{
			Name: container.Name, Config: typeurl.MarshalProto(cloneAny(container.Config)), ImageRef: container.ImageRef,
		})
	}
	return result
}

func PrepareRestoreFromProto(options *types.SandboxPrepareRestoreOptions) PrepareRestoreOptions {
	if options == nil {
		return PrepareRestoreOptions{}
	}
	result := PrepareRestoreOptions{
		OperationID: options.GetOperationID(), CheckpointPath: options.GetCheckpointPath(),
		Options: maps.Clone(options.GetOptions()), SandboxConfig: cloneAny(options.GetSandboxConfig()),
		RuntimeHandler: options.GetRuntimeHandler(),
	}
	for _, container := range options.GetContainers() {
		result.Containers = append(result.Containers, PodRestoreContainer{Name: container.GetName(), Config: cloneAny(container.GetConfig()), ImageRef: container.GetImageRef()})
	}
	return result
}

// CheckpointQuiesceController fences native work before normal sandbox retirement
// without terminating adopted tasks or removing the caller's stopped metadata.
type CheckpointQuiesceController interface {
	QuiesceCheckpoint(context.Context, string, string) error
	QuiesceRestore(context.Context, string, string) error
}

// CheckpointCapabilityController reports support for the selected runtime and its
// options. A controller serving several handlers must not infer support from one.
type CheckpointCapabilityController interface {
	CheckpointCapabilities(ctx context.Context, selected RuntimeOpts, handler, sandboxID string) (CheckpointCapabilities, error)
}

type CheckpointCapabilities struct {
	Checkpoint                 bool
	Restore                    bool
	OperationCancellation      bool
	PrepareRestore             bool
	DeferredStart              bool
	CheckpointStorageIsolation bool
}

func (c CheckpointCapabilities) ToProto() *types.SandboxCheckpointCapabilities {
	return &types.SandboxCheckpointCapabilities{Checkpoint: c.Checkpoint, Restore: c.Restore,
		OperationCancellation: c.OperationCancellation, PrepareRestore: c.PrepareRestore, DeferredStart: c.DeferredStart, CheckpointStorageIsolation: c.CheckpointStorageIsolation}
}

func CheckpointCapabilitiesFromProto(c *types.SandboxCheckpointCapabilities) CheckpointCapabilities {
	return CheckpointCapabilities{Checkpoint: c.GetCheckpoint(), Restore: c.GetRestore(),
		OperationCancellation: c.GetOperationCancellation(), PrepareRestore: c.GetPrepareRestore(), DeferredStart: c.GetDeferredStart(), CheckpointStorageIsolation: c.GetCheckpointStorageIsolation()}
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

// PodCheckpointContainer contains the caller-owned data for one container selected
// for a sandbox checkpoint.
//
// Config and Status are opaque to the generic sandbox API. A CRI caller uses
// them for ContainerConfig and ContainerStatus, while another caller or
// controller implementation may use different message types.
type PodCheckpointContainer struct {
	ID     string
	Name   string
	Config typeurl.Any
	Status typeurl.Any
}

// PodCheckpointOptions contains the data needed by a controller implementation to
// checkpoint a sandbox and its selected containers.
type PodCheckpointOptions struct {
	OperationID   string
	OutputPath    string
	SandboxConfig typeurl.Any
	Containers    []PodCheckpointContainer
	Options       map[string]string
}

// PodRestoreContainer contains the caller-owned data for one container in a
// sandbox restore. ID identifies the container that the caller created before
// invoking Restore.
type PodRestoreContainer struct {
	ID     string
	Name   string
	Config typeurl.Any
	// ImageRef is the immutable destination image identity, not its configured tag.
	ImageRef string
}

// PodRestoreOptions contains the data needed by a controller implementation to
// validate and prepare a sandbox restore.
type PodRestoreOptions struct {
	OperationID    string
	CheckpointPath string
	Options        map[string]string
	SandboxConfig  typeurl.Any
	Containers     []PodRestoreContainer
}

// RestoredContainer contains the optional containerd task checkpoint prepared
// by Restore. ID and Name identify the matching PodRestoreContainer. A controller
// owns TaskCheckpointImage until Restore succeeds; after success, the caller
// owns the image and must consume or delete it.
// Controllers that restore a container without a containerd task checkpoint
// leave TaskCheckpointImage empty.
type RestoredContainer struct {
	ID                  string
	Name                string
	TaskCheckpointImage string
}

// PodRestoreResult contains data produced while preparing caller-created
// containers for restore. On success, ownership of every non-empty task
// checkpoint image transfers to the caller.
type PodRestoreResult struct {
	RestoredContainers []RestoredContainer
}

// CheckpointController is an optional capability implemented by sandbox
// controllers that support Pod checkpoint and restore.
//
// Existing sandbox controllers remain valid without implementing this
// interface. All inputs and outputs are data, so implementations need no
// access to caller stores or lifecycle callbacks.
type CheckpointController interface {
	CheckpointPod(ctx context.Context, sandboxID string, opts PodCheckpointOptions) error
	PrepareRestoreContainers(ctx context.Context, sandboxID string, opts PodRestoreOptions) (PodRestoreResult, error)
}

// CheckpointOperationController implements the completion barrier for caller-identified
// operations. Before returning success it must join all nested work, recover
// paused tasks, and remove abandoned restore resources owned by the backend.
// Errors retain uncertainty; context cancellation alone is not completion.
// Unsupported controllers must reject caller-identified operations before effects.
type CheckpointOperationController interface {
	PodOperationCancellationSupported() bool
	CancelCheckpoint(ctx context.Context, sandboxID, operationID string) error
	CancelRestore(ctx context.Context, sandboxID, operationID string) error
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
}

// CheckpointResult is the result of Controller.Checkpoint.
type CheckpointResult struct {
	// Annotations are additional key-value data about the checkpoint.
	Annotations map[string]string
	// Extensions are optional feature data, keyed by a unique name.
	Extensions map[string]typeurl.Any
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
	// Spec is the OCI runtime spec of the container in the restored sandbox.
	Spec typeurl.Any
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

// RestoreResult is the result of Controller.Restore.
type RestoreResult struct {
	ControllerInstance
	// Extensions are optional feature data, keyed by a unique name.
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
	Shutdown(ctx context.Context, sandboxID string) error
	// Metrics queries the sandbox for metrics.
	Metrics(ctx context.Context, sandboxID string) (*types.Metric, error)
	// Update changes a part of sandbox, such as extensions/annotations/labels/spec of
	// Sandbox object, controllers may have to update the running sandbox according to the changes.
	Update(ctx context.Context, sandboxID string, sandbox Sandbox, fields ...string) error
	// Checkpoint saves the state of a started sandbox and the selected
	// containers to a directory. Controllers that do not support checkpoints
	// return errdefs.ErrNotImplemented.
	Checkpoint(ctx context.Context, sandboxID string, opts CheckpointOptions) (CheckpointResult, error)
	// Restore starts a created sandbox from a checkpoint. It is called in place
	// of Start. The checkpoint can come from a different sandbox. Controllers
	// that do not support checkpoints return errdefs.ErrNotImplemented.
	Restore(ctx context.Context, sandboxID string, opts RestoreOptions) (RestoreResult, error)
}

type ControllerInstance struct {
	SandboxID string
	Pid       uint32
	CreatedAt time.Time
	Address   string
	Version   uint32
	Labels    map[string]string
	Spec      typeurl.Any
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

// ValidateOperationID applies the same opaque identity bound at every transport.
func ValidateOperationID(id string) error {
	if id == "" || len(id) > 128 {
		return fmt.Errorf("pod operation ID must contain 1 to 128 bytes: %w", errdefs.ErrInvalidArgument)
	}
	return nil
}

// PodCheckpointExtension identifies CRI checkpoint metadata on the Sandbox API.
const PodCheckpointExtension = "io.containerd.cri.pod-checkpoint"

func (o PodCheckpointOptions) SandboxOptions() (CheckpointOptions, error) {
	if err := ValidateOperationID(o.OperationID); err != nil {
		return CheckpointOptions{}, err
	}
	metadata := &types.PodCheckpointMetadata{OperationID: o.OperationID, SandboxConfig: typeurl.MarshalProto(o.SandboxConfig), Containers: make(map[string]*types.PodCheckpointMetadata_Container, len(o.Containers))}
	result := CheckpointOptions{Path: o.OutputPath, Annotations: o.Options}
	for _, c := range o.Containers {
		result.Containers = append(result.Containers, CheckpointContainer{ID: c.ID, Name: c.Name})
		metadata.Containers[c.ID] = &types.PodCheckpointMetadata_Container{Config: typeurl.MarshalProto(c.Config), Status: typeurl.MarshalProto(c.Status)}
	}
	extension, err := anypb.New(metadata)
	if err != nil {
		return CheckpointOptions{}, err
	}
	result.Extensions = map[string]typeurl.Any{PodCheckpointExtension: extension}
	return result, nil
}

// PodCheckpointFromOptions decodes the CRI extension on a generic sandbox checkpoint.
func PodCheckpointFromOptions(o CheckpointOptions) (PodCheckpointOptions, error) {
	extension := typeurl.MarshalProto(o.Extensions[PodCheckpointExtension])
	if extension == nil {
		return PodCheckpointOptions{}, errdefs.ErrNotImplemented
	}
	var m types.PodCheckpointMetadata
	if err := extension.UnmarshalTo(&m); err != nil {
		return PodCheckpointOptions{}, fmt.Errorf("invalid CRI checkpoint metadata: %v: %w", err, errdefs.ErrInvalidArgument)
	}
	if err := ValidateOperationID(m.OperationID); err != nil {
		return PodCheckpointOptions{}, err
	}
	result := PodCheckpointOptions{OperationID: m.OperationID, OutputPath: o.Path, Options: o.Annotations, SandboxConfig: m.SandboxConfig}
	for _, c := range o.Containers {
		data := m.Containers[c.ID]
		if data == nil {
			return PodCheckpointOptions{}, fmt.Errorf("missing checkpoint metadata for container %q: %w", c.ID, errdefs.ErrInvalidArgument)
		}
		result.Containers = append(result.Containers, PodCheckpointContainer{ID: c.ID, Name: c.Name, Config: data.Config, Status: data.Status})
		delete(m.Containers, c.ID)
	}
	if len(m.Containers) != 0 {
		return PodCheckpointOptions{}, fmt.Errorf("unselected containers in checkpoint metadata: %w", errdefs.ErrInvalidArgument)
	}
	return result, nil
}

// PodRestoreExtension carries CRI's deferred-start requirements on RestoreSandbox.
const PodRestoreExtension = "io.containerd.cri.pod-restore"
