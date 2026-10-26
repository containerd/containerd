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
	"fmt"

	"github.com/containerd/containerd/v2/core/sandbox"
	"github.com/containerd/containerd/v2/internal/cri/server/podoperation"
	containerstore "github.com/containerd/containerd/v2/internal/cri/store/container"
	ctrdutil "github.com/containerd/containerd/v2/internal/cri/util"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/errdefs"
	"github.com/containerd/log"
	"github.com/containerd/typeurl/v2"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
)

const podRestoreTransactionKey = "io.cri-containerd.restore"

func init() {
	typeurl.Register(&podRestoreTransaction{}, "github.com/containerd/cri", "PodRestoreTransaction")
}

// podRestoreTransaction is saved with the initial record of a sandbox created
// by RestorePod. It stays uncommitted until every restored container's task
// checkpoint reference is saved; startup recovery removes uncommitted sandboxes.
type podRestoreTransaction struct {
	Version     int
	Committed   bool
	OperationID string
}

func loadPodRestoreTransaction(record sandbox.Sandbox) (*podRestoreTransaction, error) {
	transaction := new(podRestoreTransaction)
	if err := record.GetExtension(podRestoreTransactionKey, transaction); err != nil {
		return nil, err
	}
	if transaction.Version != 1 {
		return nil, fmt.Errorf("unsupported restore transaction version %d for sandbox %q: %w", transaction.Version, record.ID, errdefs.ErrFailedPrecondition)
	}
	return transaction, nil
}

func (c *criService) commitPodRestore(ctx context.Context, sandboxID string) error {
	record, err := c.client.SandboxStore().Get(ctx, sandboxID)
	if err != nil {
		return err
	}
	transaction, err := loadPodRestoreTransaction(record)
	if err != nil {
		return err
	}
	transaction.Committed = true
	if err := record.AddExtension(podRestoreTransactionKey, transaction); err != nil {
		return err
	}
	_, err = c.client.SandboxStore().Update(ctx, record, "extensions."+podRestoreTransactionKey)
	return err
}

// rollbackPodRestore uses the ordinary CRI lifecycle, which also delegates
// backend cleanup to the selected controller. Never discard a transaction
// because its resources failed to load into the in-memory stores.
func (c *criService) rollbackPodRestore(ctx context.Context, sandboxID string) error {
	namespace, err := namespaces.NamespaceRequired(ctx)
	if err != nil {
		return err
	}
	cleanupCtx, cancel := ctrdutil.DeferContext()
	defer cancel()
	cleanupCtx = namespaces.WithNamespace(cleanupCtx, namespace)
	cleanupCtx = podoperation.WithCleanup(cleanupCtx, ctx)
	if _, err := c.sandboxStore.Get(sandboxID); err != nil {
		return fmt.Errorf("restore sandbox %q is not loaded: %w", sandboxID, err)
	}
	containers, err := c.client.Containers(cleanupCtx)
	if err != nil {
		return err
	}
	for _, container := range containers {
		info, err := container.Info(cleanupCtx)
		if err != nil {
			return err
		}
		if info.SandboxID == sandboxID {
			if _, err := c.containerStore.Get(container.ID()); err != nil {
				return fmt.Errorf("restore container %q is not loaded: %w", container.ID(), err)
			}
		}
	}
	_, err = c.removePodSandbox(cleanupCtx, &runtime.RemovePodSandboxRequest{PodSandboxId: sandboxID})
	return err
}

// recoverPodRestores removes the sandboxes of restores interrupted before they
// were committed. Failed transactions retain their metadata for later cleanup
// without preventing unrelated Pods from using the runtime.
func (c *criService) recoverPodRestores(ctx context.Context) error {
	records, err := c.client.SandboxStore().List(ctx)
	if err != nil {
		return err
	}
	for _, record := range records {
		if _, ok := record.Extensions[podRestoreTransactionKey]; !ok {
			continue
		}
		transaction, transactionErr := loadPodRestoreTransaction(record)
		if transactionErr == nil && transaction.Committed {
			continue
		}
		// A crash may follow saving some task checkpoints but precede the
		// transaction commit. Keep those containers from being started if
		// cleanup fails and CRI continues serving unrelated Pods.
		for _, container := range c.containerStore.List() {
			if container.SandboxID != record.ID {
				continue
			}
			if err := container.Status.Update(func(status containerstore.Status) (containerstore.Status, error) {
				status.RestorePending = true
				return status, nil
			}); err != nil {
				log.G(ctx).WithError(err).WithField("container", container.ID).Error("Failed to retain pending Pod restore state")
			}
		}
		if transactionErr != nil {
			log.G(ctx).WithError(transactionErr).WithField("sandbox", record.ID).Error("Failed to load Pod restore transaction")
			continue
		}
		// Serve the completion barrier before recovering its resources; it
		// persists ownership and any cleanup RPC uncertainty.
		if transaction.OperationID != "" {
			continue
		}
		if err := c.rollbackPodRestore(ctx, record.ID); err != nil {
			log.G(ctx).WithError(err).WithField("sandbox", record.ID).Error("Failed to roll back interrupted Pod restore")
		}
	}
	return nil
}
