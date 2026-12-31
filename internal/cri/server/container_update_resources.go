//go:build windows || linux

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
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	crmetadata "github.com/checkpoint-restore/checkpointctl/lib"
	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/containers"
	containerstore "github.com/containerd/containerd/v2/internal/cri/store/container"
	ctrdutil "github.com/containerd/containerd/v2/internal/cri/util"
	"github.com/containerd/errdefs"
	"github.com/containerd/go-runc"
	"github.com/containerd/log"
	"github.com/containerd/typeurl/v2"
	runtimespec "github.com/opencontainers/runtime-spec/specs-go"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
)

type CheckpointAndRestoreInfo struct {
	Type           string `json:"type"`
	Transport      string `json:"transport"`
	Round          int    `json:"round"`
	Location       string `json:"location"`
	DstNode        string `json:"dstNode"`
	DataPath       string `json:"dataPath"`
	PageServerPort int    `json:"pageServerPort"`
}

const (
	CriuPipeRunning = '1'
	CriuPipeStop    = '2'
	InitPidFile     = "init.pid"
)

func parseCriuState(annotationValue string) (string, int, error) {
	if annotationValue == "" {
		return "", 0, errors.New("criu-state annotation is empty")
	}

	if annotationValue == criuStateLastCheck {
		return "finally-checkpoint", 0, nil
	}

	parts := strings.Split(annotationValue, ";")
	correctPartsLen := 2
	if len(parts) != correctPartsLen {
		return "", 0, fmt.Errorf("invalid annotation format, annotationValue:%s", annotationValue)
	}
	var criuType string
	var round int
	var err error
	switch parts[0] {
	case "INC_RESTORE":
		criuType = "inc_restore"
	case "LAST_RESTORE":
		criuType = "finally_restore"
	default:
		return "", 0, fmt.Errorf("unknown restore type: %s", parts[0])
	}

	round, err = strconv.Atoi(parts[1])
	if err != nil {
		return "", 0, fmt.Errorf("invalid round format: %v", err)
	}

	return criuType, round, nil
}

// UpdateContainerResources updates ContainerConfig of the container.
func (c *criService) UpdateContainerResources(ctx context.Context, r *runtime.UpdateContainerResourcesRequest) (retRes *runtime.UpdateContainerResourcesResponse, retErr error) {
	container, err := c.containerStore.Get(r.GetContainerId())
	if err != nil {
		return nil, fmt.Errorf("failed to find container: %w", err)
	}

	sandbox, err := c.sandboxStore.Get(container.SandboxID)
	if err != nil {
		return nil, err
	}

	defer c.nri.BlockPluginSync().Unblock()

	criuState := r.Annotations[criuStateKey]
	log.G(ctx).Infof("UpdateContainerResources start, containerid:%s, Annotations:%s", r.GetContainerId(), criuState)

	if criuState != "" {
		criuType, round, err := parseCriuState(criuState)
		if err != nil {
			log.G(ctx).Errorf("UpdateContainerResources parseCriuState failed err: %v", err)
		} else if criuType == "finally-checkpoint" {
			specFile := filepath.Join(c.getContainerRootDir(r.GetContainerId()), "config.json")
			err = SetCriuState(ctx, specFile, criuState) //nolint:staticcheck // non-Linux stub always reports unsupported
			if err != nil {                              //nolint:staticcheck // non-Linux stub always reports unsupported
				log.G(ctx).Errorf("UpdateContainerResources SetCriuState err: %v", err)
				return nil, err
			}

			log.G(ctx).Infof("UpdateContainerResources last ckpt finish")
			return &runtime.UpdateContainerResourcesResponse{}, nil
		} else if criuType == "inc_restore" || criuType == "finally_restore" {
			var crInfo CheckpointAndRestoreInfo
			parseErr := json.Unmarshal([]byte(sandbox.Config.Annotations["dhac-livemigrate"]), &crInfo)
			if parseErr != nil {
				log.G(ctx).Debugf("UpdateContainerResources unmarshal err: %v", parseErr)
			}
			restoreRound := round - 1
			pipePath := filepath.Join(crInfo.Location, crmetadata.CheckpointDirectory, strconv.Itoa(restoreRound), "okpipe")

			log.G(ctx).Infof("UpdateContainerResources criuType:%s, round:%d, pipePath:%s", criuType, round, pipePath)

			writeCmd := byte(CriuPipeRunning)
			if criuType == "finally_restore" {
				writeCmd = byte(CriuPipeStop)
			}

			pipeFile, err := os.OpenFile(pipePath, os.O_WRONLY, 0)
			if err != nil {
				log.G(ctx).Errorf("UpdateContainerResources failed to open pipe: %v", err)
				return nil, fmt.Errorf("failed to open pipe: %w", err)
			}
			if _, err := pipeFile.Write([]byte{writeCmd}); err != nil {
				log.G(ctx).Errorf("UpdateContainerResources failed to write pipe: %v", err)
				return nil, fmt.Errorf("failed to write pipe: %w", err)
			}
			defer pipeFile.Close()

			if criuType == "finally_restore" {
				start := time.Now()
				timeout := 3 * time.Second
				log.G(ctx).Infof("UpdateContainerResources finally-restore start")
				id := r.GetContainerId()
				cntr, err := c.containerStore.Get(id)
				if err != nil {
					return nil, fmt.Errorf("an error occurred when try to find container %q: %w", r.GetContainerId(), err)
				}
				meta := cntr.Metadata
				sandboxID := meta.SandboxID
				pidFile := filepath.Join(c.config.StateDir, "io.containerd.runtime.v2.task", "k8s.io", id, InitPidFile)
				pid := 0
				for time.Since(start) < timeout {
					pid, err = runc.ReadPidFile(pidFile)
					if err == nil {
						break
					}
					log.G(ctx).Errorf("UpdateContainerResources ReadPidFile error: %v", err)
					var waitTime time.Duration = 100
					time.Sleep(waitTime * time.Millisecond)
				}
				if err != nil {
					log.G(ctx).Errorf("UpdateContainerResources failed to retrieve OCI runtime container pid: %v", err)
					return nil, fmt.Errorf("failed to retrieve OCI runtime container pid: %w", err)
				}
				log.G(ctx).Infof("UpdateContainerResources get pid: %d", pid)
				if err := cntr.Status.UpdateSync(func(status containerstore.Status) (containerstore.Status, error) {
					if pid < 0 {
						return status, fmt.Errorf("restore returned a PID < 0 (%d); that should not happen", pid)
					}
					status.Pid = uint32(pid)
					status.StartedAt = time.Now().UnixNano()
					return status, nil
				}); err != nil {
					return nil, fmt.Errorf("failed to update container %q state: %v", id, err)
				}

				c.generateAndSendContainerEvent(ctx, id, sandboxID, runtime.ContainerEventType_CONTAINER_STARTED_EVENT)

				task, err := cntr.Container.Task(ctx, nil)
				if err != nil {
					return nil, fmt.Errorf("failed to get task for container %q: %v", id, err)
				}

				exitCh, err := task.Wait(ctrdutil.NamespacedContext())
				if err != nil {
					return nil, fmt.Errorf("failed to wait for container task: %v", err)
				}

				defer func() {
					if retErr != nil {
						deferCtx, deferCancel := ctrdutil.DeferContext()
						defer deferCancel()
						err = c.nri.StopContainer(deferCtx, &sandbox, &cntr)
						if err != nil {
							log.G(deferCtx).WithError(err).Errorf("NRI stop failed for failed container %q", id)
						}
					}
				}()
				c.startContainerExitMonitor(context.Background(), id, task.Pid(), exitCh)
			}

			log.G(ctx).Infof("UpdateContainerResources last restore finish")
			return &runtime.UpdateContainerResourcesResponse{}, nil
		}
	}

	resources := r.GetLinux()
	updated, err := c.nri.UpdateContainerResources(ctx, &sandbox, &container, resources)
	if err != nil {
		return nil, fmt.Errorf("NRI container update failed: %w", err)
	}
	if updated != nil {
		r.Linux = updated
	}

	// Update resources in status update transaction, so that:
	// 1) There won't be race condition with container start.
	// 2) There won't be concurrent resource update to the same container.
	if err := container.Status.UpdateSync(func(status containerstore.Status) (containerstore.Status, error) {
		return c.updateContainerResources(ctx, container, r, status)
	}); err != nil {
		return nil, fmt.Errorf("failed to update resources: %w", err)
	}

	err = c.nri.PostUpdateContainerResources(ctx, &sandbox, &container)
	if err != nil {
		log.G(ctx).WithError(err).Errorf("NRI post-update notification failed")
	}

	log.G(ctx).Infof("UpdateContainerResources finished")
	return &runtime.UpdateContainerResourcesResponse{}, nil
}

func (c *criService) updateContainerResources(ctx context.Context,
	cntr containerstore.Container,
	r *runtime.UpdateContainerResourcesRequest,
	status containerstore.Status) (newStatus containerstore.Status, retErr error) {

	newStatus = status
	id := cntr.ID
	// Do not update the container when there is a removal in progress.
	if status.Removing {
		return newStatus, fmt.Errorf("container %q is in removing state", id)
	}

	// Update container spec. If the container is not started yet, updating
	// spec makes sure that the resource limits are correct when start;
	// if the container is already started, updating spec is still required,
	// the spec will become our source of truth for resource limits.
	oldSpec, err := cntr.Container.Spec(ctx)
	if err != nil {
		return newStatus, fmt.Errorf("failed to get container spec: %w", err)
	}
	newSpec, err := updateOCIResource(ctx, oldSpec, r, c.config)
	if err != nil {
		return newStatus, fmt.Errorf("failed to update resource in spec: %w", err)
	}

	if err := updateContainerSpec(ctx, cntr.Container, newSpec); err != nil {
		return newStatus, err
	}
	defer func() {
		if retErr != nil {
			deferCtx, deferCancel := ctrdutil.DeferContext()
			defer deferCancel()
			// Reset spec on error.
			if err := updateContainerSpec(deferCtx, cntr.Container, oldSpec); err != nil {
				log.G(ctx).WithError(err).Errorf("Failed to update spec %+v for container %q", oldSpec, id)
			}
		} else {
			// Update container status only when the spec is updated
			newStatus = copyResourcesToStatus(newSpec, status)
		}
	}()

	// If container is not running, only update spec is enough, new resource
	// limit will be applied when container start.
	if status.State() != runtime.ContainerState_CONTAINER_RUNNING {
		return newStatus, nil
	}

	task, err := cntr.Container.Task(ctx, nil)
	if err != nil {
		if errdefs.IsNotFound(err) {
			// Task exited already.
			return newStatus, nil
		}
		return newStatus, fmt.Errorf("failed to get task: %w", err)
	}
	// newSpec.Linux / newSpec.Windows won't be nil
	if err := task.Update(ctx, containerd.WithResources(getResources(newSpec))); err != nil {
		if errdefs.IsNotFound(err) {
			// Task exited already.
			return newStatus, nil
		}
		return newStatus, fmt.Errorf("failed to update resources: %w", err)
	}
	return newStatus, nil
}

// updateContainerSpec updates container spec.
func updateContainerSpec(ctx context.Context, cntr containerd.Container, spec *runtimespec.Spec) error {
	s, err := typeurl.MarshalAny(spec)
	if err != nil {
		return fmt.Errorf("failed to marshal spec %+v: %w", spec, err)
	}
	if err := cntr.Update(ctx, func(ctx context.Context, client *containerd.Client, c *containers.Container) error {
		c.Spec = s
		return nil
	}); err != nil {
		return fmt.Errorf("failed to update container spec: %w", err)
	}
	return nil
}
