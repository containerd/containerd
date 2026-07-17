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
	"strings"
	"time"

	"github.com/containerd/log"

	"github.com/containerd/containerd/v2/core/sandbox"
	"github.com/containerd/containerd/v2/internal/cri/server/podoperation"
	"github.com/containerd/containerd/v2/internal/cri/util"
	"github.com/containerd/containerd/v2/pkg/namespaces"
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
	actual, loaded := c.podOperations.LoadOrStore(namespace, m)
	if !loaded {
		for _, record := range m.RecoveryRecords() {
			c.schedulePodOperationCleanup(namespaces.WithNamespace(ctx, namespace), record.Kind, record.ID)
		}
	}
	return actual.(*podoperation.Manager), nil
}

func (c *criService) recoverPodOperations(ctx context.Context) error {
	_, err := c.podOperationManager(ctx)
	return err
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
		backend, err := c.sandboxService.SandboxController(record.Backend)
		if err != nil {
			return err
		}
		controller, ok := backend.(sandbox.CheckpointOperationController)
		if !ok {
			return fmt.Errorf("sandbox controller %q does not support Pod operation cancellation: %w", record.Backend, errdefs.ErrNotImplemented)
		}
		if kind == podoperation.Checkpoint {
			return controller.CancelCheckpoint(ctx, record.ResourceID, record.ID)
		}
		if err := controller.CancelRestore(ctx, record.ResourceID, record.ID); err != nil {
			return err
		}
		loaded, err := c.podRestoreCancellationLoaded(ctx, record.ResourceID)
		if err != nil {
			return err
		}
		if !loaded {
			if record.ReservationID != "" {
				c.sandboxNameIndex.ReleaseByKey(record.ReservationID)
			}
			return nil
		}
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
		if record.ReservationID != "" {
			c.sandboxNameIndex.ReleaseByKey(record.ReservationID)
		}
		return nil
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
			err := c.cancelPodOperation(ctx, kind, id)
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
