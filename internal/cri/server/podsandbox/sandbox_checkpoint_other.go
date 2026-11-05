//go:build !linux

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

	"github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/sandbox"
	"github.com/containerd/errdefs"
)

// CheckpointService does nothing on this platform: Pod checkpoint and restore
// are implemented only on Linux.
type CheckpointService struct{}

type CheckpointServiceOptions struct {
	RuntimeRoot   string
	Shims         checkpointShimManager
	Client        *client.Client
	RootDir       string
	OperationsDir string
	// ShimPath is the custom PATH environment variable from the shim manager.
	ShimPath string
}

func NewCheckpointService(CheckpointServiceOptions) (*CheckpointService, error) {
	return &CheckpointService{}, nil
}

func (c *CheckpointService) CheckpointPod(context.Context, string, sandbox.PodCheckpointOptions) error {
	return errdefs.ErrNotImplemented
}

func (c *CheckpointService) PrepareRestoreContainers(context.Context, string, sandbox.PodRestoreOptions) (sandbox.PodRestoreResult, error) {
	return sandbox.PodRestoreResult{}, errdefs.ErrNotImplemented
}

func (c *CheckpointService) Recover(context.Context) error {
	return nil
}

func (c *CheckpointService) RecoverInBackground() {}

func (c *CheckpointService) cleanupRestoreImages(context.Context, string) error {
	return nil
}

func (c *CheckpointService) CancelCheckpoint(context.Context, string, string) error {
	return errdefs.ErrNotImplemented
}
func (c *CheckpointService) CancelRestore(context.Context, string, string) error {
	return errdefs.ErrNotImplemented
}

func (c *CheckpointService) CheckpointCapabilities(context.Context, sandbox.RuntimeOpts, string, string) (sandbox.CheckpointCapabilities, error) {
	return sandbox.CheckpointCapabilities{}, nil
}

func (c *CheckpointService) QuiesceCheckpoint(context.Context, string, string) error {
	return errdefs.ErrNotImplemented
}
func (c *CheckpointService) QuiesceRestore(context.Context, string, string) error {
	return errdefs.ErrNotImplemented
}
