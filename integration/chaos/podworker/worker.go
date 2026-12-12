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

package podworker

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	runtimeapi "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/containerd/containerd/v2/integration/chaos/utils"
	"github.com/containerd/containerd/v2/integration/images"
)

const (
	namespace          = "chaos"
	containerName      = "busybox"
	stepTimeout        = 10 * time.Second
	execTimeoutSeconds = 5
	removeRetry        = time.Second
	removeTimeout      = 2 * time.Minute
	usernsHostID       = 65536
	usernsLength       = 65536
)

// TODO: Reuse shared CRI sandbox/container config options once extracted from integration/main_test.go.
type Option func(sb *runtimeapi.PodSandboxConfig, ctr *runtimeapi.ContainerConfig)

func WithHostNetwork() Option {
	return func(sb *runtimeapi.PodSandboxConfig, _ *runtimeapi.ContainerConfig) {
		sb.Linux.SecurityContext.NamespaceOptions.Network = runtimeapi.NamespaceMode_NODE
	}
}

func WithUserNamespace() Option {
	return func(sb *runtimeapi.PodSandboxConfig, ctr *runtimeapi.ContainerConfig) {
		userns := &runtimeapi.UserNamespace{
			Mode: runtimeapi.NamespaceMode_POD,
			Uids: []*runtimeapi.IDMapping{{ContainerId: 0, HostId: usernsHostID, Length: usernsLength}},
			Gids: []*runtimeapi.IDMapping{{ContainerId: 0, HostId: usernsHostID, Length: usernsLength}},
		}
		sb.Linux.SecurityContext.NamespaceOptions.UsernsOptions = userns
		if ctr.Linux == nil {
			ctr.Linux = &runtimeapi.LinuxContainerConfig{}
		}
		if ctr.Linux.SecurityContext == nil {
			ctr.Linux.SecurityContext = &runtimeapi.LinuxContainerSecurityContext{}
		}
		if ctr.Linux.SecurityContext.NamespaceOptions == nil {
			ctr.Linux.SecurityContext.NamespaceOptions = &runtimeapi.NamespaceOption{}
		}
		ctr.Linux.SecurityContext.NamespaceOptions.UsernsOptions = userns
	}
}

type PodConfig struct {
	Options []Option
	Exec    [][]string
}

type Worker struct {
	CRI          runtimeapi.RuntimeServiceClient
	CgroupParent string
}

func (w *Worker) Run(ctx context.Context, namePrefix string, cfg PodConfig) (retErr error) {
	name := fmt.Sprintf("%s-%016x", cmp.Or(namePrefix, "pod"), rand.Uint64())
	defer func() {
		if retErr != nil {
			retErr = fmt.Errorf("%s: %w", name, retErr)
		}
	}()

	sbCfg, ctrCfg := w.buildConfigs(name, cfg.Options)
	sandboxID, err := w.runPodSandbox(ctx, sbCfg)
	if err != nil {
		return err
	}
	defer func() {
		retErr = errors.Join(retErr, w.removeSandbox(context.WithoutCancel(ctx), sandboxID))
	}()

	containerID, err := w.createContainer(ctx, sandboxID, ctrCfg, sbCfg)
	if err != nil {
		return err
	}
	defer func() {
		retErr = errors.Join(retErr, w.removeContainer(context.WithoutCancel(ctx), containerID))
	}()

	if err := w.startContainer(ctx, containerID); err != nil {
		return err
	}

	var errs []error
	for _, cmd := range cfg.Exec {
		errs = append(errs, w.execSync(ctx, containerID, cmd...))
	}
	return errors.Join(errs...)
}

func (w *Worker) buildConfigs(name string, opts []Option) (*runtimeapi.PodSandboxConfig, *runtimeapi.ContainerConfig) {
	sb := &runtimeapi.PodSandboxConfig{
		Metadata: &runtimeapi.PodSandboxMetadata{Name: name, Namespace: namespace, Uid: name},
		Linux: &runtimeapi.LinuxPodSandboxConfig{
			CgroupParent: w.CgroupParent,
			SecurityContext: &runtimeapi.LinuxSandboxSecurityContext{
				NamespaceOptions: &runtimeapi.NamespaceOption{Network: runtimeapi.NamespaceMode_POD},
			},
		},
	}
	ctr := &runtimeapi.ContainerConfig{
		Metadata: &runtimeapi.ContainerMetadata{Name: containerName},
		Image:    &runtimeapi.ImageSpec{Image: images.Get(images.BusyBox)},
		Command:  []string{"sleep", "3600"},
	}
	for _, opt := range opts {
		opt(sb, ctr)
	}
	return sb, ctr
}

func (w *Worker) runPodSandbox(ctx context.Context, cfg *runtimeapi.PodSandboxConfig) (string, error) {
	resp, err := utils.WithTimeoutResult(ctx, stepTimeout, func(ctx context.Context) (*runtimeapi.RunPodSandboxResponse, error) {
		return w.CRI.RunPodSandbox(ctx, &runtimeapi.RunPodSandboxRequest{Config: cfg})
	})
	if err != nil {
		return "", fmt.Errorf("RunPodSandbox: %w", err)
	}
	return resp.PodSandboxId, nil
}

func (w *Worker) createContainer(ctx context.Context, sandboxID string, cfg *runtimeapi.ContainerConfig, sbCfg *runtimeapi.PodSandboxConfig) (string, error) {
	resp, err := utils.WithTimeoutResult(ctx, stepTimeout, func(ctx context.Context) (*runtimeapi.CreateContainerResponse, error) {
		return w.CRI.CreateContainer(ctx, &runtimeapi.CreateContainerRequest{
			PodSandboxId:  sandboxID,
			Config:        cfg,
			SandboxConfig: sbCfg,
		})
	})
	if err != nil {
		return "", fmt.Errorf("CreateContainer: %w", err)
	}
	return resp.ContainerId, nil
}

func (w *Worker) startContainer(ctx context.Context, containerID string) error {
	return utils.WithTimeout(ctx, stepTimeout, func(ctx context.Context) error {
		if _, err := w.CRI.StartContainer(ctx, &runtimeapi.StartContainerRequest{ContainerId: containerID}); err != nil {
			return fmt.Errorf("StartContainer: %w", err)
		}
		return nil
	})
}

func (w *Worker) execSync(ctx context.Context, containerID string, cmd ...string) error {
	resp, err := utils.WithTimeoutResult(ctx, stepTimeout, func(ctx context.Context) (*runtimeapi.ExecSyncResponse, error) {
		return w.CRI.ExecSync(ctx, &runtimeapi.ExecSyncRequest{
			ContainerId: containerID,
			Cmd:         cmd,
			Timeout:     execTimeoutSeconds,
		})
	})
	if err != nil {
		return fmt.Errorf("ExecSync %v: %w", cmd, err)
	}
	if resp.ExitCode != 0 {
		return fmt.Errorf("ExecSync %v: exit %d, stderr %q", cmd, resp.ExitCode, resp.Stderr)
	}
	return nil
}

func (w *Worker) removeContainer(ctx context.Context, containerID string) error {
	return utils.WithTimeout(ctx, stepTimeout, func(ctx context.Context) error {
		if _, err := w.CRI.StopContainer(ctx, &runtimeapi.StopContainerRequest{ContainerId: containerID}); err != nil {
			return fmt.Errorf("StopContainer: %w", err)
		}
		if _, err := w.CRI.RemoveContainer(ctx, &runtimeapi.RemoveContainerRequest{ContainerId: containerID}); err != nil {
			return fmt.Errorf("RemoveContainer: %w", err)
		}
		return nil
	})
}

func (w *Worker) removeSandbox(ctx context.Context, sandboxID string) error {
	return utils.Retry(ctx, removeRetry, removeTimeout, func(ctx context.Context) error {
		return utils.WithTimeout(ctx, stepTimeout, func(ctx context.Context) error {
			if _, err := w.CRI.StopPodSandbox(ctx, &runtimeapi.StopPodSandboxRequest{PodSandboxId: sandboxID}); err != nil {
				return fmt.Errorf("StopPodSandbox: %w", err)
			}
			if _, err := w.CRI.RemovePodSandbox(ctx, &runtimeapi.RemovePodSandboxRequest{PodSandboxId: sandboxID}); err != nil {
				return fmt.Errorf("RemovePodSandbox: %w", err)
			}
			return nil
		})
	})
}
