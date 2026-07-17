//go:build linux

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
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/containerd/containerd/v2/internal/cri/server/podoperation"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/errdefs"
)

func (c *CheckpointService) operationRecoveryAllowed(ctx context.Context, namespace string, kind int32, id string) error {
	if id == "" {
		if podoperation.ID(ctx) != "" {
			return podoperation.ErrUncertain
		}
		return nil
	}
	if podoperation.ID(ctx) != id {
		return podoperation.ErrUncertain
	}
	if !filepath.IsAbs(c.operationsDir) {
		return errors.New("pod operation state directory must be absolute")
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return err
	}
	return podoperation.CanRecover(ctx, podoperation.Directory(c.operationsDir, namespace), strings.TrimSpace(string(boot)), kind, id)
}

func (c *CheckpointService) CancelCheckpoint(ctx context.Context, sandboxID, operationID string) error {
	namespace, err := namespaces.NamespaceRequired(ctx)
	if err != nil {
		return err
	}
	if err := c.operationRecoveryAllowed(ctx, namespace, 1, operationID); err != nil {
		return err
	}
	key := podCheckpointKey(namespace, sandboxID)
	if _, busy := c.podCheckpointsInProgress.LoadOrStore(key, struct{}{}); busy {
		return errdefs.ErrAlreadyExists
	}
	defer c.podCheckpointsInProgress.Delete(key)
	marker, err := readPodCheckpointMarker(c.podCheckpointMarkerPath(namespace, sandboxID))
	// The admission owner has joined. With no marker, it never froze anything,
	// or completed its recorded recovery before returning.
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if marker.OperationID != operationID || marker.Namespace != namespace || marker.SandboxID != sandboxID {
		return podoperation.ErrUncertain
	}
	return podoperation.Join(ctx, func(joined context.Context) error { return c.recoverPodCheckpointMarkerOwned(joined, marker) })
}

func (c *CheckpointService) CancelRestore(ctx context.Context, sandboxID, operationID string) error {
	// The controller has no shim-level durable abort-and-wait implementation.
	// Removing checkpoint images cannot acknowledge surviving start work.
	return errdefs.ErrNotImplemented
}
