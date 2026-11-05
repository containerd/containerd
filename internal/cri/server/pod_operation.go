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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/containerd/log"

	"github.com/containerd/containerd/v2/core/sandbox"
	"github.com/containerd/containerd/v2/internal/cri/server/podoperation"
	"github.com/containerd/containerd/v2/internal/cri/util"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	shimoperation "github.com/containerd/containerd/v2/pkg/shim/podoperation"
	"github.com/containerd/errdefs"
	"google.golang.org/protobuf/proto"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

type restoreReservationKey struct{}

func podOperationNamespace(ctx context.Context) string {
	namespace, ok := namespaces.Namespace(ctx)
	if !ok {
		return "k8s.io"
	}
	return namespace
}

func (c *criService) podOperationManager(ctx context.Context) (*podoperation.Manager, error) {
	if !podOperationCancellationSupported() {
		return nil, errdefs.ErrNotImplemented
	}
	namespace := podOperationNamespace(ctx)
	if value, ok := c.podOperations.Load(namespace); ok {
		return value.(*podoperation.Manager), nil
	}
	if !filepath.IsAbs(c.config.RootDir) {
		return nil, errors.New("CRI root directory must be absolute for Pod operation cancellation")
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return nil, err
	}
	m, err := podoperation.New(podoperation.Directory(filepath.Join(c.config.RootDir, "pod-operations"), namespace), strings.TrimSpace(string(boot)))
	if err != nil {
		return nil, err
	}
	if err := m.FenceExistingSources(func() ([]string, error) {
		records, err := c.client.SandboxStore().List(ctx)
		if err != nil {
			return nil, err
		}
		ids := make([]string, 0, len(records))
		for _, record := range records {
			ids = append(ids, record.ID)
		}
		return ids, nil
	}); err != nil {
		return nil, fmt.Errorf("list possible sources of an unreadable checkpoint: %w", err)
	}
	actual, loaded := c.podOperations.LoadOrStore(namespace, m)
	if !loaded {
		if err := m.RecoveryError(); err != nil {
			log.G(ctx).WithError(err).Error("Pod operation journal needs repair; new checkpoints and restores are disabled until restart")
		}
		for _, record := range m.RecoveryRecords() {
			c.schedulePodOperationCleanup(namespaces.WithNamespace(ctx, namespace), record.Kind, record.ID)
		}
	}
	return actual.(*podoperation.Manager), nil
}

func (c *criService) recoverPodOperations(ctx context.Context) error {
	manager, err := c.lifecycleOperationManager(ctx)
	if err != nil || manager == nil {
		return err
	}
	return manager.PruneRetirements(func(id string) (bool, error) {
		if _, err := c.sandboxStore.Get(id); err == nil {
			return true, nil
		} else if !errdefs.IsNotFound(err) {
			return false, err
		}
		_, err := c.client.SandboxStore().Get(ctx, id)
		if errdefs.IsNotFound(err) {
			return false, nil
		}
		return err == nil, err
	})
}

func (c *criService) runPodOperation(ctx context.Context, kind int32, id string, request proto.Message, fn func(context.Context) (proto.Message, error)) ([]byte, error) {
	m, err := c.podOperationManager(ctx)
	if err != nil {
		return nil, err
	}
	payload, err := proto.MarshalOptions{Deterministic: true}.Marshal(request)
	if err != nil {
		return nil, err
	}
	fingerprint := sha256.Sum256(payload)
	ctx = namespaces.WithNamespace(ctx, podOperationNamespace(ctx))
	operationKind := shimoperation.Checkpoint
	if kind == podoperation.Restore {
		operationKind = shimoperation.Restore
	}
	ctx = shimoperation.With(ctx, operationKind, id)
	metadata := ""
	reservation := ""
	admitted := false
	if restore, ok := request.(*cri.RestorePodRequest); ok {
		target := restore.GetConfig().GetMetadata()
		if target == nil || target.Name == "" || target.Namespace == "" || target.Uid == "" {
			return nil, fmt.Errorf("restore sandbox metadata requires namespace, name and UID: %w", errdefs.ErrInvalidArgument)
		}
		identity, err := json.Marshal([]any{target.Namespace, target.Name, target.Uid, target.Attempt})
		if err != nil {
			return nil, err
		}
		metadata = string(identity)
		reservation = util.GenerateID()
		if err := c.sandboxNameIndex.Reserve(makeSandboxName(target), reservation); err != nil {
			return nil, fmt.Errorf("restore target sandbox metadata is already owned: %v: %w", err, errdefs.ErrAlreadyExists)
		}
		defer func() {
			if !admitted {
				c.sandboxNameIndex.ReleaseByKey(reservation)
			}
		}()
	}
	response, runErr := m.RunWithMetadata(ctx, kind, id, hex.EncodeToString(fingerprint[:]), metadata, func(ctx context.Context) ([]byte, error) {
		if reservation != "" {
			if err := podoperation.SetReservation(ctx, reservation); err != nil {
				return nil, err
			}
			admitted = true
			ctx = context.WithValue(ctx, restoreReservationKey{}, reservation)
		}
		response, err := fn(ctx)
		if err != nil {
			return nil, err
		}
		return proto.Marshal(response)
	})
	if runErr != nil && !errors.Is(runErr, podoperation.ErrDuplicate) {
		if _, err := podoperation.Read(m.StateDirectory(), kind, id); errors.Is(err, os.ErrNotExist) {
			return response, runErr
		}
		if ctx.Err() == nil {
			cleanupErr := c.cancelPodOperation(ctx, kind, id)
			if cleanupErr == nil {
				return response, runErr
			}
			runErr = errors.Join(runErr, fmt.Errorf("pod operation cleanup: %w", cleanupErr))
		}
		c.schedulePodOperationCleanup(ctx, kind, id)
	}
	return response, runErr
}

func (c *criService) CheckpointPod(ctx context.Context, r *cri.CheckpointPodRequest) (*cri.CheckpointPodResponse, error) {
	if r == nil {
		return nil, fmt.Errorf("checkpoint request is required: %w", errdefs.ErrInvalidArgument)
	}
	if err := requirePodCheckpointDeadline(ctx, "pod checkpoint"); err != nil {
		return nil, err
	}
	payload, err := c.runPodOperation(ctx, podoperation.Checkpoint, util.GenerateID(), r, func(ctx context.Context) (proto.Message, error) { return c.checkpointPod(ctx, r) })
	if err != nil {
		return nil, err
	}
	result := new(cri.CheckpointPodResponse)
	if err := proto.Unmarshal(payload, result); err != nil {
		return nil, err
	}
	return result, nil
}

func (c *criService) RestorePod(ctx context.Context, r *cri.RestorePodRequest) (*cri.RestorePodResponse, error) {
	if r == nil {
		return nil, fmt.Errorf("restore request is required: %w", errdefs.ErrInvalidArgument)
	}
	if err := requirePodCheckpointDeadline(ctx, "pod restore"); err != nil {
		return nil, err
	}
	payload, err := c.runPodOperation(ctx, podoperation.Restore, util.GenerateID(), r, func(ctx context.Context) (proto.Message, error) { return c.restorePod(ctx, r) })
	if err != nil {
		return nil, err
	}
	result := new(cri.RestorePodResponse)
	if err := proto.Unmarshal(payload, result); err != nil {
		return nil, err
	}
	return result, nil
}

func (c *criService) cancelPodOperation(ctx context.Context, kind int32, id string) error {
	if err := requirePodCheckpointDeadline(ctx, "Pod operation cancellation"); err != nil {
		return err
	}
	if kind != podoperation.Checkpoint && kind != podoperation.Restore {
		return fmt.Errorf("unsupported Pod operation type: %w", errdefs.ErrInvalidArgument)
	}
	m, err := c.podOperationManager(ctx)
	if err != nil {
		return err
	}
	ctx = namespaces.WithNamespace(ctx, podOperationNamespace(ctx))
	return m.Cancel(ctx, kind, id, func(ctx context.Context, record podoperation.Record) error {
		if record.Fingerprint == "" || (!record.MayHaveEffects && record.ResourceID == "") {
			if record.ReservationID != "" {
				c.sandboxNameIndex.ReleaseByKey(record.ReservationID)
			}
			return nil
		}
		if record.ResourceID == "" || record.Backend == "" {
			return fmt.Errorf("pod operation has no recorded sandbox or backend identity: %w", errdefs.ErrFailedPrecondition)
		}
		if kind == podoperation.Restore {
			if err := m.ResourceError(record.ResourceID, id); err != nil {
				return err
			}
			if err := m.RetireResource(ctx, record.ResourceID, c.quiescePodOperation); err != nil {
				return err
			}
		}
		if err := c.cancelPodOperationBackend(ctx, record); err != nil {
			return err
		}
		if kind == podoperation.Checkpoint {
			return removePodCheckpointStage(record.Output)
		}
		loaded, err := c.podRestoreCancellationLoaded(ctx, record.ResourceID)
		if err != nil {
			return err
		}
		if loaded {
			if err := podoperation.Join(ctx, func(joined context.Context) error { return c.rollbackPodRestore(joined, record.ResourceID) }); err != nil {
				return err
			}
			loaded, err = c.podRestoreCancellationLoaded(ctx, record.ResourceID)
			if err != nil {
				return err
			}
			if loaded {
				return fmt.Errorf("restore sandbox %q remains loaded: %w", record.ResourceID, errdefs.ErrFailedPrecondition)
			}
		}
		if record.ReservationID != "" {
			c.sandboxNameIndex.ReleaseByKey(record.ReservationID)
		}
		return m.ForgetRemovedResource(record.ResourceID)
	})
}

func (c *criService) podOperationRecoveryAllowed(ctx context.Context, kind int32, id string) error {
	if id == "" {
		if podoperation.ID(ctx) != "" {
			return podoperation.ErrUncertain
		}
		return nil
	}
	if podoperation.ID(ctx) != id {
		return podoperation.ErrUncertain
	}
	if !filepath.IsAbs(c.config.RootDir) {
		return errors.New("CRI root directory must be absolute for Pod operation recovery")
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return err
	}
	return podoperation.CanRecover(ctx, podoperation.Directory(filepath.Join(c.config.RootDir, "pod-operations"), podOperationNamespace(ctx)), strings.TrimSpace(string(boot)), kind, id)
}

// Backend support is checked for the selected handler before admitting effects.
func podOperationCancellationSupported() bool { return runtime.GOOS == "linux" }

// An empty in-memory store does not establish absence after daemon restart.
func (c *criService) podRestoreCancellationLoaded(ctx context.Context, id string) (bool, error) {
	if _, err := c.sandboxStore.Get(id); err == nil {
		return true, nil
	} else if !errdefs.IsNotFound(err) {
		return false, err
	}
	if _, err := c.client.SandboxStore().Get(ctx, id); err == nil {
		return false, fmt.Errorf("restore sandbox %q has not been loaded: %w", id, errdefs.ErrFailedPrecondition)
	} else if !errdefs.IsNotFound(err) {
		return false, err
	}
	containers, err := c.client.Containers(ctx)
	if err != nil {
		return false, err
	}
	for _, container := range containers {
		info, err := container.Info(ctx)
		if err != nil {
			return false, err
		}
		if info.SandboxID == id {
			return false, fmt.Errorf("restore container %q remains without its sandbox: %w", container.ID(), errdefs.ErrFailedPrecondition)
		}
	}
	return false, nil
}

func (c *criService) podOperationRecoveryContext() context.Context {
	c.podOperationLifecycle.Do(func() { c.podOperationContext, c.podOperationCancel = context.WithCancel(context.Background()) })
	return c.podOperationContext
}

func (c *criService) stopPodOperationRecovery() {
	c.podOperationRecoveryContext()
	c.podOperationLifecycleLock.Lock()
	c.podOperationCancel()
	c.podOperationLifecycleLock.Unlock()
	c.podOperationWorkers.Wait()
}

// Cleanup belongs to the runtime after an interrupted request stops waiting.
// Keep one retry owner and the durable reservation while settlement is uncertain.
func (c *criService) schedulePodOperationCleanup(owner context.Context, kind int32, id string) {
	namespace := podOperationNamespace(owner)
	recovery := c.podOperationRecoveryContext()
	key := fmt.Sprintf("%s/%d/%s", namespace, kind, id)
	if _, exists := c.podOperationCleanups.LoadOrStore(key, struct{}{}); exists {
		return
	}
	c.podOperationLifecycleLock.Lock()
	if recovery.Err() != nil {
		c.podOperationLifecycleLock.Unlock()
		c.podOperationCleanups.Delete(key)
		return
	}
	c.podOperationWorkers.Add(1)
	c.podOperationLifecycleLock.Unlock()
	go func() {
		defer c.podOperationWorkers.Done()
		defer c.podOperationCleanups.Delete(key)
		delay := time.Second
		previous := ""
		for recovery.Err() == nil {
			ctx, cancel := context.WithTimeout(namespaces.WithNamespace(recovery, namespace), time.Minute)
			manager, err := c.podOperationManager(ctx)
			if err == nil {
				var record podoperation.Record
				record, err = podoperation.Read(manager.StateDirectory(), kind, id)
				if errors.Is(err, os.ErrNotExist) {
					cancel()
					return
				}
				if err == nil && record.QuiesceOnly() {
					err = manager.Quiesce(ctx, kind, id, c.quiescePodOperation)
				} else if err == nil {
					err = c.cancelPodOperation(ctx, kind, id)
				}
			}
			cancel()
			if err == nil {
				return
			}
			if err.Error() != previous {
				log.G(recovery).WithError(err).WithField("operation", id).Error("Pod operation cleanup remains pending")
				previous = err.Error()
			}
			timer := time.NewTimer(delay)
			select {
			case <-recovery.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			delay = min(2*delay, time.Minute)
		}
	}()
}

// RetirePodOperations owns only the operation barrier. Exit publication and CRI
// resource cleanup remain with their ordinary lifecycle callers.
func (c *criService) RetirePodOperations(ctx context.Context, sandboxID string) error {
	manager, err := c.sandboxOperationManager(ctx, sandboxID)
	if err != nil {
		return err
	}
	if manager == nil {
		return nil
	}
	if !c.config.CheckpointRestoreEnabled() && !manager.HasResource(sandboxID) {
		return nil
	}
	return manager.RetireResource(ctx, sandboxID, c.quiescePodOperation)
}

func (c *criService) lifecycleOperationManager(ctx context.Context) (*podoperation.Manager, error) {
	if !podOperationCancellationSupported() {
		return nil, nil
	}
	if !c.config.CheckpointRestoreEnabled() {
		if value, loaded := c.podOperations.Load(podOperationNamespace(ctx)); loaded {
			return value.(*podoperation.Manager), nil
		}
		directory := podoperation.Directory(filepath.Join(c.config.RootDir, "pod-operations"), podOperationNamespace(ctx))
		if _, err := os.Stat(directory); os.IsNotExist(err) {
			return nil, nil
		} else if err != nil {
			return nil, err
		}
	}
	return c.podOperationManager(ctx)
}

func (c *criService) sandboxOperationManager(ctx context.Context, sandboxID string) (*podoperation.Manager, error) {
	m, err := c.lifecycleOperationManager(ctx)
	if err != nil || m == nil || m.RecoveryError() == nil {
		return m, err
	}
	sb, err := c.sandboxStore.Get(sandboxID)
	if err != nil && !errdefs.IsNotFound(err) {
		return nil, err
	}
	if err := m.ResourceError(sandboxID, sb.PodRestoreOperationID); err != nil {
		return nil, err
	}
	return m, nil
}

func (c *criService) withPodResource(ctx context.Context, sandboxID string, fn func(context.Context) error) error {
	manager, err := c.sandboxOperationManager(ctx, sandboxID)
	if err != nil {
		return err
	}
	if manager == nil {
		return fn(ctx)
	}
	return manager.AttachResource(ctx, sandboxID, func(ctx context.Context) error {
		sb, err := c.sandboxStore.Get(sandboxID)
		if err != nil {
			return err
		}
		if sb.PodRestoreOperationID != "" {
			if podoperation.ID(ctx) == sb.PodRestoreOperationID {
				return fn(ctx)
			}
			record, err := podoperation.Read(manager.StateDirectory(), podoperation.Restore, sb.PodRestoreOperationID)
			if err != nil {
				return err
			}
			if record.ResourceID != sandboxID {
				return podoperation.ErrMismatch
			}
			if record.Canceled {
				return podoperation.ErrCanceled
			}
			if !record.Succeeded || record.Uncertain {
				return podoperation.ErrUncertain
			}
			ctx = shimoperation.With(ctx, shimoperation.Restore, record.ID)
		}
		return fn(ctx)
	})
}

func (c *criService) quiescePodOperation(ctx context.Context, record podoperation.Record) error {
	if record.BackendNotStarted || record.Fingerprint == "" || (!record.MayHaveEffects && record.ResourceID == "") {
		return nil
	}
	if record.ResourceID == "" || record.Backend == "" {
		return podoperation.ErrUncertain
	}
	backend, err := c.sandboxService.SandboxController(record.Backend)
	if err != nil {
		return err
	}
	controller, ok := backend.(sandbox.CheckpointQuiesceController)
	if !ok {
		return fmt.Errorf("sandbox controller %q cannot retire Pod operations without stopping adopted tasks: %w", record.Backend, errdefs.ErrNotImplemented)
	}
	if record.Kind == podoperation.Checkpoint {
		return controller.QuiesceCheckpoint(ctx, record.ResourceID, record.ID)
	}
	return controller.QuiesceRestore(ctx, record.ResourceID, record.ID)
}

func (c *criService) cancelPodOperationBackend(ctx context.Context, record podoperation.Record) error {
	if record.BackendSettled {
		return nil
	}
	if record.BackendNotStarted {
		return podoperation.SetBackendSettled(ctx)
	}
	backend, err := c.sandboxService.SandboxController(record.Backend)
	if err != nil {
		return err
	}
	controller, ok := backend.(sandbox.CheckpointOperationController)
	if !ok {
		return fmt.Errorf("sandbox controller %q does not support Pod operation cancellation: %w", record.Backend, errdefs.ErrNotImplemented)
	}
	if record.Kind == podoperation.Checkpoint {
		err = controller.CancelCheckpoint(ctx, record.ResourceID, record.ID)
	} else {
		err = controller.CancelRestore(ctx, record.ResourceID, record.ID)
	}
	if err != nil {
		return err
	}
	return podoperation.SetBackendSettled(ctx)
}

func (c *criService) settleStoppedPodOperations(ctx context.Context, sandboxID string) error {
	manager, err := c.sandboxOperationManager(ctx, sandboxID)
	if err != nil || manager == nil {
		return err
	}
	return manager.CancelResourceBackend(ctx, sandboxID, c.cancelPodOperationBackend)
}

func (c *criService) retireSandboxTask(ctx context.Context, sandboxID string) (bool, error) {
	if err := c.RetirePodOperations(ctx, sandboxID); err != nil {
		return false, err
	}
	manager, err := c.sandboxOperationManager(ctx, sandboxID)
	if err != nil || manager == nil {
		return false, err
	}
	return manager.HasResource(sandboxID), nil
}
