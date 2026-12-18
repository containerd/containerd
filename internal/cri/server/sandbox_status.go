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
	"fmt"
	"time"

	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"

	podsandboxtypes "github.com/containerd/containerd/v2/internal/cri/server/podsandbox/types"
	sandboxstore "github.com/containerd/containerd/v2/internal/cri/store/sandbox"
	"github.com/containerd/errdefs"
	"github.com/containerd/log"
	"github.com/containerd/typeurl/v2"
)

// PodSandboxStatus returns the status of the PodSandbox.
func (c *criService) PodSandboxStatus(ctx context.Context, r *runtime.PodSandboxStatusRequest) (*runtime.PodSandboxStatusResponse, error) {
	sandbox, err := c.sandboxStore.Get(r.GetPodSandboxId())
	if err != nil {
		return nil, fmt.Errorf("an error occurred when try to find sandbox: %w", err)
	}

	ip, additionalIPs, err := c.getIPs(sandbox)
	if err != nil {
		return nil, fmt.Errorf("failed to get sandbox ip: %w", err)
	}

	var (
		createdAt time.Time
		state     string
		info      map[string]string
	)
	cstatus, err := c.sandboxService.SandboxStatus(ctx, sandbox.Sandboxer, sandbox.ID, r.GetVerbose())
	if err != nil {
		// If the shim died unexpectedly (segfault etc.) let's set the state as
		// NOTREADY and not just error out to make k8s and clients like crictl
		// happy. If we get back ErrNotFound from controller.Status above while
		// we're using the shim-mode controller, this is a decent indicator it
		// exited unexpectedly. We can use the fact that we successfully retrieved
		// the sandbox object from the store above to tell that this is true, otherwise
		// if we followed the normal k8s convention of StopPodSandbox -> RemovePodSandbox,
		// we wouldn't have that object in the store anymore.
		if !errdefs.IsNotFound(err) {
			return nil, fmt.Errorf("failed to query controller status: %w", err)
		}
		state = runtime.PodSandboxState_SANDBOX_NOTREADY.String()
	} else {
		state = cstatus.State
		createdAt = cstatus.CreatedAt
		info = cstatus.Info
	}

	if info == nil {
		info = make(map[string]string)
	}
	if _, ok := info["info"]; !ok && r.GetVerbose() {
		// Build the sandbox info when the controller does not provide it,
		// including when the controller no longer has the sandbox.
		sandboxInfo, err := c.client.SandboxStore().Get(ctx, sandbox.ID)
		if err != nil && !errdefs.IsNotFound(err) {
			log.G(ctx).WithError(err).Warnf("Failed to get sandbox %q from metadata store", sandbox.ID)
		}
		if info["info"], err = toCRISandboxInfo(ctx, sandbox, state, sandboxInfo.Runtime.Name, sandboxInfo.Runtime.Options); err != nil {
			return nil, err
		}
	}
	if err := setUpdatedResources(ctx, sandbox, info); err != nil {
		return nil, err
	}

	if createdAt.IsZero() {
		createdAt = sandbox.Status.Get().CreatedAt
	}
	if createdAt.IsZero() || createdAt.UnixNano() == 0 {
		// CRI doesn't allow CreatedAt == 0.
		sandboxInfo, err := c.client.SandboxStore().Get(ctx, sandbox.ID)
		if err != nil {
			return nil, fmt.Errorf("failed to get sandbox %q from metadata store: %w", sandbox.ID, err)
		}
		createdAt = sandboxInfo.CreatedAt
	}

	return &runtime.PodSandboxStatusResponse{
		Status: toCRISandboxStatus(sandbox.Metadata, state, createdAt, ip, additionalIPs),
		Info:   info,
	}, nil
}

func (c *criService) getIPs(sandbox sandboxstore.Sandbox) (string, []string, error) {
	config := sandbox.Config

	// For sandboxes using the node network we are not
	// responsible for reporting the IP.
	if hostNetwork(config) {
		return "", nil, nil
	}

	if closed, err := sandbox.NetNS.Closed(); err != nil {
		return "", nil, fmt.Errorf("check network namespace closed: %w", err)
	} else if closed {
		return "", nil, nil
	}

	return sandbox.IP, sandbox.AdditionalIPs, nil
}

// setUpdatedResources sets updated pod sandbox resources in the sandbox info.
func setUpdatedResources(ctx context.Context, sandbox sandboxstore.Sandbox, info map[string]string) error {
	var sbInfo podsandboxtypes.SandboxInfo
	if info == nil {
		return nil
	}
	if i, ok := info["info"]; ok {
		if err := json.Unmarshal([]byte(i), &sbInfo); err != nil {
			return fmt.Errorf("failed to unmarshal sandbox info: %w", err)
		}
	}

	if overhead := sandbox.Status.Get().Overhead; overhead != nil {
		sbInfo.Overhead = overhead
	}
	if resources := sandbox.Status.Get().Resources; resources != nil {
		sbInfo.Resources = resources
	}

	infoBytes, err := json.Marshal(sbInfo)
	if err != nil {
		return fmt.Errorf("failed to marshal sandbox info: %w", err)
	}
	info["info"] = string(infoBytes)

	return nil
}

// toCRISandboxStatus converts sandbox metadata into CRI pod sandbox status.
func toCRISandboxStatus(meta sandboxstore.Metadata, status string, createdAt time.Time, ip string, additionalIPs []string) *runtime.PodSandboxStatus {
	// Set sandbox state to NOTREADY by default.
	state := runtime.PodSandboxState_SANDBOX_NOTREADY
	if value, ok := runtime.PodSandboxState_value[status]; ok {
		state = runtime.PodSandboxState(value)
	}
	nsOpts := meta.Config.GetLinux().GetSecurityContext().GetNamespaceOptions()
	var ips []*runtime.PodIP
	for _, additionalIP := range additionalIPs {
		ips = append(ips, &runtime.PodIP{Ip: additionalIP})
	}
	return &runtime.PodSandboxStatus{
		Id:        meta.ID,
		Metadata:  meta.Config.GetMetadata(),
		State:     state,
		CreatedAt: createdAt.UnixNano(),
		Network: &runtime.PodSandboxNetworkStatus{
			Ip:            ip,
			AdditionalIps: ips,
		},
		Linux: &runtime.LinuxPodSandboxStatus{
			Namespaces: &runtime.Namespace{
				Options: nsOpts,
			},
		},
		Labels:         meta.Config.GetLabels(),
		Annotations:    meta.Config.GetAnnotations(),
		RuntimeHandler: meta.RuntimeHandler,
	}
}

// toCRISandboxInfo builds the sandbox info of a verbose status response from
// what CRI stores about the sandbox. A sandbox that is not ready is reported
// as deleted. The runtime type and options are those of the stored sandbox
// record, and are empty when the record cannot be read.
func toCRISandboxInfo(ctx context.Context, sandbox sandboxstore.Sandbox, state string, runtimeType string, runtimeOptions typeurl.Any) (string, error) {
	si := &podsandboxtypes.SandboxInfo{
		Pid:         sandbox.Status.Get().Pid,
		Status:      "deleted",
		RuntimeType: runtimeType,
		Config:      sandbox.Config,
		CNIResult:   sandbox.CNIResult,
		Metadata:    &sandbox.Metadata,
	}
	if state == runtime.PodSandboxState_SANDBOX_READY.String() {
		si.Status = "running"
	}
	if runtimeOptions != nil && runtimeOptions.GetValue() != nil {
		opts, err := typeurl.UnmarshalAny(runtimeOptions)
		if err != nil {
			log.G(ctx).WithError(err).Warnf("Failed to get runtime options of sandbox %q", sandbox.ID)
		}
		si.RuntimeOptions = opts
	}

	if sandbox.NetNS != nil {
		// Add network closed information if sandbox is not using host network.
		closed, err := sandbox.NetNS.Closed()
		if err != nil {
			return "", fmt.Errorf("failed to check network namespace closed: %w", err)
		}
		si.NetNSClosed = closed
	}

	infoBytes, err := json.Marshal(si)
	if err != nil {
		return "", fmt.Errorf("failed to marshal info %v: %w", si, err)
	}
	return string(infoBytes), nil
}
