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
	"time"

	"github.com/containerd/log"
	imagespec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/sandbox"
	criconfig "github.com/containerd/containerd/v2/internal/cri/config"
)

type criSandboxService struct {
	sandboxControllers map[string]sandbox.Controller
	config             *criconfig.Config
}

func newCriSandboxService(config *criconfig.Config, sandboxers map[string]sandbox.Controller) *criSandboxService {
	return &criSandboxService{
		sandboxControllers: sandboxers,
		config:             config,
	}
}

func (c *criSandboxService) SandboxController(sandboxer string) (sandbox.Controller, error) {
	sbController, ok := c.sandboxControllers[sandboxer]
	if !ok {
		return nil, fmt.Errorf("failed to get sandbox controller by %s", sandboxer)
	}
	return sbController, nil
}

func (c *criSandboxService) CreateSandbox(ctx context.Context, info sandbox.Sandbox, opts ...sandbox.CreateOpt) error {
	ctrl, err := c.SandboxController(info.Sandboxer)
	if err != nil {
		return err
	}
	return ctrl.Create(ctx, info, opts...)
}

func (c *criSandboxService) StartSandbox(ctx context.Context, sandboxer string, sandboxID string) (sandbox.ControllerInstance, error) {
	ctrl, err := c.SandboxController(sandboxer)
	if err != nil {
		return sandbox.ControllerInstance{}, err
	}
	return ctrl.Start(ctx, sandboxID)
}

func (c *criSandboxService) WaitSandbox(ctx context.Context, sandboxer string, sandboxID string) (<-chan client.ExitStatus, error) {
	ctrl, err := c.SandboxController(sandboxer)
	if err != nil {
		return nil, err
	}

	ch := make(chan client.ExitStatus, 1)
	go func() {
		defer close(ch)

		exitStatus, err := ctrl.Wait(ctx, sandboxID)
		if err != nil {
			// A failed wait is not an exit: the shim may be gone, or the wait
			// RPC may have failed. The exit monitor cannot tell the two apart
			// from the unknown exit status below and stops the sandbox, so log
			// the cause with the sandbox it applies to.
			log.G(ctx).WithError(err).WithFields(log.Fields{
				"sandboxID": sandboxID,
				"sandboxer": sandboxer,
			}).Error("failed to wait for sandbox, reporting an unknown exit status")

			ch <- *client.NewExitStatus(client.UnknownExitStatus, time.Time{}, err)
			return
		}

		ch <- *client.NewExitStatus(exitStatus.ExitStatus, exitStatus.ExitedAt, nil)
	}()

	return ch, nil
}

func (c *criSandboxService) SandboxStatus(ctx context.Context, sandboxer string, sandboxID string, verbose bool) (sandbox.ControllerStatus, error) {
	ctrl, err := c.SandboxController(sandboxer)
	if err != nil {
		return sandbox.ControllerStatus{}, err
	}
	return ctrl.Status(ctx, sandboxID, verbose)
}

func (c *criSandboxService) SandboxPlatform(ctx context.Context, sandboxer string, sandboxID string) (imagespec.Platform, error) {
	ctrl, err := c.SandboxController(sandboxer)
	if err != nil {
		return imagespec.Platform{}, err
	}
	return ctrl.Platform(ctx, sandboxID)
}

func (c *criSandboxService) ShutdownSandbox(ctx context.Context, sandboxer string, sandboxID string) error {
	ctrl, err := c.SandboxController(sandboxer)
	if err != nil {
		return err
	}
	return ctrl.Shutdown(ctx, sandboxID)
}

func (c *criSandboxService) UpdateSandbox(ctx context.Context, sandboxer string, sandboxID string, sandbox sandbox.Sandbox, fields ...string) error {
	ctrl, err := c.SandboxController(sandboxer)
	if err != nil {
		return err
	}
	return ctrl.Update(ctx, sandboxID, sandbox, fields...)
}

func (c *criSandboxService) StopSandbox(ctx context.Context, sandboxer, sandboxID string, opts ...sandbox.StopOpt) error {
	ctrl, err := c.SandboxController(sandboxer)
	if err != nil {
		return err
	}
	return ctrl.Stop(ctx, sandboxID, opts...)
}
