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
	"time"

	"github.com/containerd/errdefs"
	"github.com/containerd/log"
	"github.com/containerd/typeurl/v2"
	"github.com/opencontainers/selinux/go-selinux"
	"golang.org/x/sync/errgroup"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/sandbox"
	criconfig "github.com/containerd/containerd/v2/internal/cri/config"
	cio "github.com/containerd/containerd/v2/internal/cri/io"
	crilabels "github.com/containerd/containerd/v2/internal/cri/labels"
	containerstore "github.com/containerd/containerd/v2/internal/cri/store/container"
	sandboxstore "github.com/containerd/containerd/v2/internal/cri/store/sandbox"
	ctrdutil "github.com/containerd/containerd/v2/internal/cri/util"
	containerdio "github.com/containerd/containerd/v2/pkg/cio"
	"github.com/containerd/containerd/v2/pkg/netns"
)

// NOTE: The recovery logic has following assumption: when the cri plugin is down:
// 1) Files (e.g. root directory, netns) and checkpoint maintained by the plugin MUST NOT be
// touched. Or else, recovery logic for those containers/sandboxes may return error.
// 2) Containerd containers may be deleted, but SHOULD NOT be added. Or else, recovery logic
// for the newly added container/sandbox will return error, because there is no corresponding root
// directory created.
// 3) Containerd container tasks may exit or be stopped, deleted. Even though current logic could
// tolerant tasks being created or started, we prefer that not to happen.

// recover recovers system state from containerd and status checkpoint.
func (c *criService) recover(ctx context.Context) error {
	// Recover all sandboxes. Every controller rebuilt its own state in its
	// plugin initialization; the store records are replayed against them here.
	records, err := c.client.SandboxStore().List(ctx)
	if err != nil {
		return fmt.Errorf("failed to list sandboxes from API: %w", err)
	}
	liveSandboxes := c.recoverSandboxes(ctx, records)

	for _, sb := range c.sandboxStore.List() {
		status := sb.Status.Get()
		if status.State == sandboxstore.StateNotReady {
			continue
		}
		exitCh, err := c.sandboxService.WaitSandbox(ctrdutil.NamespacedContext(), sb.Sandboxer, sb.ID)
		if err != nil {
			log.G(ctx).WithError(err).Error("failed to wait sandbox")
			continue
		}
		c.startSandboxExitMonitor(context.Background(), sb.ID, exitCh)
	}
	// Recover all containers.
	containers, err := c.client.Containers(ctx, crilabels.Filter(crilabels.ContainerKindLabel, crilabels.ContainerKindContainer))
	if err != nil {
		return fmt.Errorf("failed to list containers: %w", err)
	}
	eg, ctx2 := errgroup.WithContext(ctx)
	for _, container := range containers {
		eg.Go(func() error {
			cntr, exitCh, pid, err := c.loadContainer(ctx2, container)
			if err != nil {
				log.G(ctx2).
					WithError(err).
					WithField("container", container.ID()).
					Error("Failed to load container")

				return nil
			}
			log.G(ctx2).Debugf("Loaded container %+v", cntr)
			if err := c.containerStore.Add(cntr); err != nil {
				return fmt.Errorf("failed to add container %q to store: %w", container.ID(), err)
			}
			if exitCh != nil {
				// Start the exit monitor. This should run after that container has been added to the container store.
				c.startContainerExitMonitor(context.Background(), cntr.ID, pid, exitCh)
			}
			if err := c.containerNameIndex.Reserve(cntr.Name, cntr.ID); err != nil {
				return fmt.Errorf("failed to reserve container name %q: %w", cntr.Name, err)
			}
			return nil
		})
	}
	if err := eg.Wait(); err != nil {
		return err
	}

	// Recover all images.
	if err := c.ImageService.CheckImages(ctx); err != nil {
		return fmt.Errorf("failed to check images: %w", err)
	}

	// Clean up, with best effort, the sandbox and container directories left
	// behind by containers that were deleted unexpectedly. A sandbox directory
	// is live while its sandbox record is in the store, whether or not the
	// sandbox could be recovered, or while a pause container of that id exists.
	//
	// TODO: drop the pause container query once podsandbox/ is removed.
	// RemovePodSandbox deletes the record after the pause container. The query
	// only matters for a pause container that does not have a record.
	pauseContainers, err := c.client.Containers(ctx, crilabels.Filter(crilabels.ContainerKindLabel, crilabels.ContainerKindSandbox))
	if err != nil {
		return fmt.Errorf("failed to list sandbox containers: %w", err)
	}
	for _, cntr := range pauseContainers {
		liveSandboxes[cntr.ID()] = struct{}{}
	}
	liveContainers := make(map[string]struct{}, len(containers))
	for _, cntr := range containers {
		liveContainers[cntr.ID()] = struct{}{}
	}

	// Cleanup orphaned sandbox and container directories without corresponding containerd container.
	for _, cleanup := range []struct {
		live   map[string]struct{}
		base   string
		errMsg string
	}{
		{
			live:   liveSandboxes,
			base:   filepath.Join(c.config.RootDir, sandboxesDir),
			errMsg: "failed to cleanup orphaned sandbox directories",
		},
		{
			live:   liveSandboxes,
			base:   filepath.Join(c.config.StateDir, sandboxesDir),
			errMsg: "failed to cleanup orphaned volatile sandbox directories",
		},
		{
			live:   liveContainers,
			base:   filepath.Join(c.config.RootDir, containersDir),
			errMsg: "failed to cleanup orphaned container directories",
		},
		{
			live:   liveContainers,
			base:   filepath.Join(c.config.StateDir, containersDir),
			errMsg: "failed to cleanup orphaned volatile container directories",
		},
	} {
		if err := cleanupOrphanedIDDirs(ctx, cleanup.live, cleanup.base); err != nil {
			return fmt.Errorf("%s: %w", cleanup.errMsg, err)
		}
	}
	return nil
}

// sandboxRecoveryConcurrency is the number of sandbox controllers queried at
// a time during recovery.
const sandboxRecoveryConcurrency = 16

// recoverSandboxes rebuilds the CRI cache and reserves sandbox names.
// It returns all stored IDs so orphan cleanup preserves even skipped sandboxes.
func (c *criService) recoverSandboxes(ctx context.Context, records []sandbox.Sandbox) map[string]struct{} {
	live := make(map[string]struct{}, len(records))
	// Each query may take the whole recovery timeout. Run them in parallel,
	// sandboxRecoveryConcurrency at a time.
	var g errgroup.Group
	g.SetLimit(sandboxRecoveryConcurrency)
	for _, record := range records {
		live[record.ID] = struct{}{}
		var metadata sandboxstore.Metadata
		if err := record.GetExtension(sandboxstore.MetadataKey, &metadata); err != nil {
			log.G(ctx).WithError(err).WithField("sandbox", record.ID).Error("Failed to read the metadata of the stored sandbox, skipping it")
			continue
		}

		g.Go(func() error {
			sb := c.loadSandbox(ctx, record, metadata)
			log.G(ctx).Debugf("Loaded sandbox %+v", sb)
			if err := c.sandboxStore.Add(sb); err != nil {
				log.G(ctx).WithError(err).WithField("sandbox", record.ID).Error("Failed to cache the stored sandbox, skipping it")
				return nil
			}
			if err := c.sandboxNameIndex.Reserve(sb.Name, sb.ID); err != nil {
				// Another stored sandbox has the same name. Both are served and
				// kubelet removes the one it does not want.
				log.G(ctx).WithError(err).WithField("sandbox", record.ID).Error("Failed to reserve the name of the stored sandbox")
			}
			return nil
		})
	}
	g.Wait()
	return live
}

// loadSandbox builds the cached view of a stored sandbox from its record, its
// CRI metadata and the status of its controller. The controller is the
// authority on liveness. ErrNotFound means the controller does not have an
// instance for the sandbox and the sandbox is not ready. Any other error
// leaves the state unknown and the exit monitor keeps watching the sandbox.
func (c *criService) loadSandbox(ctx context.Context, record sandbox.Sandbox, metadata sandboxstore.Metadata) sandboxstore.Sandbox {
	ctx, cancel := context.WithTimeout(ctx, loadContainerTimeout)
	defer cancel()

	status := sandboxstore.Status{
		State:     sandboxstore.StateUnknown,
		CreatedAt: record.CreatedAt,
	}
	if !metadata.CreatedAt.IsZero() {
		status.CreatedAt = metadata.CreatedAt
	}
	var endpoint sandboxstore.Endpoint

	cstatus, err := c.sandboxService.SandboxStatus(ctx, record.Sandboxer, record.ID, false)
	switch {
	case err == nil:
		switch cstatus.State {
		case runtime.PodSandboxState_SANDBOX_READY.String():
			status.State = sandboxstore.StateReady
		case runtime.PodSandboxState_SANDBOX_NOTREADY.String():
			status.State = sandboxstore.StateNotReady
		}
		if status.State == sandboxstore.StateReady {
			status.Pid = cstatus.Pid
		} else {
			status.ExitedAt = cstatus.ExitedAt
		}
		if !cstatus.CreatedAt.IsZero() {
			status.CreatedAt = cstatus.CreatedAt
		}
		endpoint.Version = cstatus.Version
		endpoint.Address = cstatus.Address
	case errdefs.IsNotFound(err):
		log.G(ctx).WithError(err).WithField("sandbox", record.ID).Info("Sandbox controller has no instance for the stored sandbox, it is not ready")
		status.State = sandboxstore.StateNotReady
	default:
		log.G(ctx).WithError(err).WithField("sandbox", record.ID).Error("Failed to recover sandbox state, it is unknown")
	}

	var updated sandboxstore.UpdatedResources
	if err := record.GetExtension(sandboxstore.UpdatedResourcesKey, &updated); err == nil {
		if updated.Resources != nil {
			status.Resources = &runtime.ContainerResources{Linux: updated.Resources}
		}
		if updated.Overhead != nil {
			status.Overhead = &runtime.ContainerResources{Linux: updated.Overhead}
		}
	} else if !errdefs.IsNotFound(err) {
		log.G(ctx).WithError(err).WithField("sandbox", record.ID).Warn("Failed to read the updated resources of the stored sandbox")
	}

	// Records written by 2.3 and 2.4 carry the SELinux process label only as
	// a controller label. The controller labels also include the pod labels,
	// and a pod label named selinux_label replaces it, so only a valid
	// SELinux context is used. The pause controller adds the process label
	// to the metadata of a pause sandbox when it recovers.
	if metadata.ProcessLabel == "" {
		if l := record.Labels["selinux_label"]; l != "" {
			if _, err := selinux.NewContext(l); err == nil {
				metadata.ProcessLabel = l
			} else {
				log.G(ctx).WithError(err).WithField("sandbox", record.ID).Warnf("Ignoring the invalid SELinux label %q of the stored sandbox", l)
			}
		}
	}

	attachments, err := sandboxAttachments(record, cstatus.Pid)
	if err != nil {
		log.G(ctx).WithError(err).WithField("sandbox", record.ID).Error("Failed to recover sandbox attachments")
		// Containers cannot join a sandbox without its attachments.
		if status.State == sandboxstore.StateReady {
			status.State = sandboxstore.StateUnknown
		}
	}

	sb := sandboxstore.NewSandbox(metadata, status)
	sb.Sandboxer = record.Sandboxer
	sb.Endpoint = endpoint
	sb.Attachments = attachments

	// Load network namespace.
	sb.NetNS = getNetNS(&metadata)
	return sb
}

// loadContainerTimeout is the default timeout for loading a container/sandbox.
// One container/sandbox hangs (e.g. containerd#2438) should not affect other
// containers/sandboxes.
// Most CRI container/sandbox related operations are per container, the ones
// which handle multiple containers at a time are:
// * ListPodSandboxes: Don't talk with containerd services.
// * ListContainers: Don't talk with containerd services.
// * ListContainerStats: Not in critical code path, a default timeout will
// be applied at CRI level.
// * Recovery logic: We should set a time for each container/sandbox recovery.
// * Event monitor: We should set a timeout for each container/sandbox event handling.
const loadContainerTimeout = 10 * time.Second

// loadContainer loads container from containerd and status checkpoint.
func (c *criService) loadContainer(ctx context.Context, cntr containerd.Container) (containerstore.Container, <-chan containerd.ExitStatus, uint32, error) {
	var exitCh <-chan containerd.ExitStatus
	var statusPid uint32
	ctx, cancel := context.WithTimeout(ctx, loadContainerTimeout)
	defer cancel()
	id := cntr.ID()
	containerDir := c.getContainerRootDir(id)
	var container containerstore.Container
	// Load container metadata.
	exts, err := cntr.Extensions(ctx)
	if err != nil {
		return container, nil, 0, fmt.Errorf("failed to get container extensions: %w", err)
	}
	ext, ok := exts[crilabels.ContainerMetadataExtension]
	if !ok {
		return container, nil, 0, fmt.Errorf("metadata extension %q not found", crilabels.ContainerMetadataExtension)
	}
	data, err := typeurl.UnmarshalAny(ext)
	if err != nil {
		return container, nil, 0, fmt.Errorf("failed to unmarshal metadata extension %q: %w", ext, err)
	}
	meta := data.(*containerstore.Metadata)

	// Load status from checkpoint.
	status, err := containerstore.LoadStatus(containerDir, id)
	if err != nil {
		log.G(ctx).WithError(err).Warnf("Failed to load container status for %q", id)
		status = unknownContainerStatus()
	}

	var containerIO *cio.ContainerIO
	err = func() error {
		// Load up-to-date status from containerd.
		t, err := cntr.Task(ctx, func(fifos *containerdio.FIFOSet) (_ containerdio.IO, err error) {
			stdoutWC, stderrWC, err := c.createContainerLoggers(meta.LogPath, meta.Config.GetTty())
			if err != nil {
				return nil, err
			}
			defer func() {
				if err != nil {
					if stdoutWC != nil {
						stdoutWC.Close()
					}
					if stderrWC != nil {
						stderrWC.Close()
					}
				}
			}()
			containerIO, err = cio.NewContainerIO(id,
				cio.WithFIFOs(fifos),
			)
			if err != nil {
				return nil, err
			}
			containerIO.AddOutput("log", stdoutWC, stderrWC)
			containerIO.Pipe()
			return containerIO, nil
		})
		if err != nil && !errdefs.IsNotFound(err) {
			return fmt.Errorf("failed to load task: %w", err)
		}
		var s containerd.Status
		var notFound bool
		if errdefs.IsNotFound(err) {
			// Task is not found.
			notFound = true
		} else {
			// Task is found. Get task status.
			s, err = t.Status(ctx)
			if err != nil {
				// It's still possible that task is deleted during this window.
				if !errdefs.IsNotFound(err) {
					return fmt.Errorf("failed to get task status: %w", err)
				}
				notFound = true
			}
		}
		if notFound {
			// Task is not created or has been deleted, use the checkpointed status
			// to generate container status.
			switch status.State() {
			case runtime.ContainerState_CONTAINER_CREATED:
				// NOTE: Another possibility is that we've tried to start the container, but
				// containerd got restarted during that. In that case, we still
				// treat the container as `CREATED`.
				containerIO, err = c.createContainerIO(id, meta.SandboxID, meta.Config)
				if err != nil {
					return fmt.Errorf("failed to create container io: %w", err)
				}
			case runtime.ContainerState_CONTAINER_RUNNING:
				// Container was in running state, but its task has been deleted,
				// set unknown exited state. Container io is not needed in this case.
				status.FinishedAt = time.Now().UnixNano()
				status.ExitCode = unknownExitCode
				status.Reason = unknownExitReason
			default:
				// Container is in exited/unknown state, return the status as it is.
			}
		} else {
			// Task status is found. Update container status based on the up-to-date task status.
			switch s.Status {
			case containerd.Created:
				// Task has been created, but not started yet. This could only happen if containerd
				// gets restarted during container start.
				// Container must be in `CREATED` state.
				if _, err := t.Delete(ctx, containerd.WithProcessKill); err != nil && !errdefs.IsNotFound(err) {
					return fmt.Errorf("failed to delete task: %w", err)
				}
				if status.State() != runtime.ContainerState_CONTAINER_CREATED {
					return fmt.Errorf("unexpected container state for created task: %q", status.State())
				}
			case containerd.Running:
				// Task is running. Container must be in `RUNNING` state, based on our assumption that
				// "task should not be started when containerd is down".
				switch status.State() {
				case runtime.ContainerState_CONTAINER_EXITED:
					return fmt.Errorf("unexpected container state for running task: %q", status.State())
				case runtime.ContainerState_CONTAINER_RUNNING:
				default:
					// This may happen if containerd gets restarted after task is started, but
					// before status is checkpointed.
					status.StartedAt = time.Now().UnixNano()
					status.Pid = t.Pid()
					statusPid = t.Pid()
				}
				// Wait for the task for exit monitor.
				// wait is a long running background request, no timeout needed.
				exitCh, err = t.Wait(ctrdutil.NamespacedContext())
				if err != nil {
					exitCh = nil
					if !errdefs.IsNotFound(err) {
						return fmt.Errorf("failed to wait for task: %w", err)
					}
					// Container was in running state, but its task has been deleted,
					// set unknown exited state.
					status.FinishedAt = time.Now().UnixNano()
					status.ExitCode = unknownExitCode
					status.Reason = unknownExitReason
				}
			case containerd.Stopped:
				// Task is stopped. Update status and delete the task.
				if _, err := t.Delete(ctx, containerd.WithProcessKill); err != nil && !errdefs.IsNotFound(err) {
					return fmt.Errorf("failed to delete task: %w", err)
				}
				status.FinishedAt = s.ExitTime.UnixNano()
				status.ExitCode = int32(s.ExitStatus)
			default:
				return fmt.Errorf("unexpected task status %q", s.Status)
			}
		}
		return nil
	}()
	if err != nil {
		log.G(ctx).WithError(err).Errorf("Failed to load container status for %q", id)
		// Only set the unknown field in this case, because other fields may
		// contain useful information loaded from the checkpoint.
		status.Unknown = true
	}
	opts := []containerstore.Opts{
		containerstore.WithStatus(status, containerDir),
		containerstore.WithContainer(cntr),
	}
	// containerIO could be nil for container in unknown state.
	if containerIO != nil {
		opts = append(opts, containerstore.WithContainerIO(containerIO))
	}
	container, err = containerstore.NewContainer(*meta, opts...)
	return container, exitCh, statusPid, err
}

func getNetNS(meta *sandboxstore.Metadata) *netns.NetNS {
	// Don't need to load netns for host network sandbox.
	if hostNetwork(meta.Config) {
		return nil
	}
	return netns.LoadNetNS(meta.NetNSPath)
}

// cleanupOrphanedIDDirs removes the per-id directories under base whose id is
// not in live.
func cleanupOrphanedIDDirs(ctx context.Context, live map[string]struct{}, base string) error {
	// Cleanup orphaned id directories.
	dirs, err := os.ReadDir(base)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to read base directory: %w", err)
	}
	for _, d := range dirs {
		if !d.IsDir() {
			log.G(ctx).Warnf("Invalid file %q found in base directory %q", d.Name(), base)
			continue
		}
		if _, ok := live[d.Name()]; ok {
			// Do not remove id directory if corresponding container is found.
			continue
		}
		dir := filepath.Join(base, d.Name())
		if err := ensureRemoveAll(ctx, dir); err != nil {
			log.G(ctx).WithError(err).Warnf("Failed to remove id directory %q", dir)
		} else {
			log.G(ctx).Debugf("Cleanup orphaned id directory %q", dir)
		}
	}
	return nil
}

// createContainerIO creates the IO of a recovered container that is not started.
// It returns nil if the sandbox is not ready, because the container cannot be
// started then.
func (c *criService) createContainerIO(containerID, sandboxID string, config *runtime.ContainerConfig) (*cio.ContainerIO, error) {
	if config == nil {
		return nil, errors.New("ContainerConfig must not be nil when creating container IO")
	}
	sb, err := c.sandboxStore.Get(sandboxID)
	if err != nil {
		return nil, fmt.Errorf("an error occurred when try to find sandbox %q: %w", sandboxID, err)
	}
	if sb.Status.Get().State == sandboxstore.StateNotReady {
		// Streaming IO needs the address of the shim, which has exited.
		return nil, nil
	}
	ociRuntime, err := c.config.GetSandboxRuntime(sb.Config, sb.Metadata.RuntimeHandler)
	if err != nil {
		return nil, fmt.Errorf("failed to get sandbox runtime: %w", err)
	}
	var containerIO *cio.ContainerIO
	switch ociRuntime.IOType {
	case criconfig.IOTypeStreaming:
		containerIO, err = cio.NewContainerIO(containerID,
			cio.WithStreams(sb.Endpoint.Address, config.GetTty(), config.GetStdin()))
	default:
		volatileContainerRootDir := c.getVolatileContainerRootDir(containerID)
		containerIO, err = cio.NewContainerIO(containerID,
			cio.WithNewFIFOs(volatileContainerRootDir, config.GetTty(), config.GetStdin()))
	}
	if err != nil {
		return nil, fmt.Errorf("failed to create container io: %w", err)
	}
	return containerIO, nil
}
