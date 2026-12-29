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
	"maps"
	"math"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"time"

	"github.com/containerd/containerd/v2/core/leases"
	sb "github.com/containerd/containerd/v2/core/sandbox"
	"github.com/containerd/containerd/v2/internal/cri/annotations"
	"github.com/containerd/containerd/v2/internal/cri/bandwidth"
	criconfig "github.com/containerd/containerd/v2/internal/cri/config"
	"github.com/containerd/containerd/v2/internal/cri/constants"
	customopts "github.com/containerd/containerd/v2/internal/cri/opts"
	"github.com/containerd/containerd/v2/internal/cri/restoreintent"
	"github.com/containerd/containerd/v2/internal/cri/server/podsandbox"
	sandboxstore "github.com/containerd/containerd/v2/internal/cri/store/sandbox"
	"github.com/containerd/containerd/v2/internal/cri/util"
	"github.com/containerd/containerd/v2/pkg/netns"
	"github.com/containerd/containerd/v2/pkg/tracing"
	"github.com/containerd/errdefs"
	"github.com/containerd/go-cni"
	"github.com/containerd/log"
	"github.com/containerd/typeurl/v2"
	"github.com/moby/sys/userns"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// RunPodSandbox creates and starts a pod-level sandbox. Runtimes should ensure
// the sandbox is in ready state.
func (c *criService) RunPodSandbox(ctx context.Context, r *runtime.RunPodSandboxRequest) (_ *runtime.RunPodSandboxResponse, retErr error) {
	ctx, span := tracing.StartSpan(ctx, tracing.Name("cri", "sandbox", "run"),
		tracing.WithNamespace(ctx),
	)
	defer span.End()

	config := r.GetConfig()
	if config == nil {
		return nil, fmt.Errorf("sandbox config must be provided: %w", errdefs.ErrInvalidArgument)
	}
	if err := restoreintent.Validate(config.GetAnnotations(), r.GetRuntimeHandler()); err != nil {
		return nil, err
	}
	restoreDigest, restoreRequested := config.GetAnnotations()[restoreintent.ManifestAnnotation]
	if restoreRequested {
		if c.restoreSessions == nil {
			return nil, fmt.Errorf("VM restore session service unavailable: %w", errdefs.ErrFailedPrecondition)
		}
		if _, err := restoreintent.Resolve(c.restoreSessions.Root, restoreDigest); err != nil { //nolint:staticcheck // non-Linux resolver stub always reports unavailable
			return nil, err
		}
	}
	log.G(ctx).Debugf("Sandbox config %+v", config)
	// Generate unique id and name for the sandbox and reserve the name.
	id := util.GenerateID()
	metadata := config.GetMetadata()
	if metadata == nil {
		return nil, errors.New("sandbox config must include metadata")
	}
	name := makeSandboxName(metadata)

	if goruntime.GOOS != "linux" && isNetworkIsolated(config) && !hostNetwork(config) {
		return nil, fmt.Errorf("network-isolated pod sandboxes are not supported on %s: %w", goruntime.GOOS, errdefs.ErrNotImplemented)
	}

	// CgroupnsOptions can be set only for containers (KEP-5714).
	if cgroupnsOpts := config.GetLinux().GetSecurityContext().GetNamespaceOptions().GetCgroupnsOptions(); cgroupnsOpts != nil {
		return nil, fmt.Errorf("cgroup namespace options must not be set for sandbox, got %v", cgroupnsOpts)
	}
	if mode := config.GetLinux().GetSecurityContext().GetNamespaceOptions().GetPid(); mode == runtime.NamespaceMode_TARGET {
		return nil, fmt.Errorf("unsupported PID namespace mode %q: %w", mode, errdefs.ErrInvalidArgument)
	}

	span.SetAttributes(
		tracing.Attribute("sandbox.id", id),
		tracing.Attribute("sandbox.name", name),
	)
	log.G(ctx).WithField("podsandboxid", id).Debugf("generated id for sandbox name %q", name)

	// cleanupErr records the last error returned by the critical cleanup operations in deferred functions,
	// like CNI teardown and stopping the running sandbox task.
	// If cleanup is not completed for some reason, the CRI-plugin will leave the sandbox
	// in a not-ready state, which can later be cleaned up by the next execution of the kubelet's syncPod workflow.
	var cleanupErr error

	// Reserve the sandbox name to avoid concurrent `RunPodSandbox` request starting the
	// same sandbox.
	if err := c.sandboxNameIndex.Reserve(name, id); err != nil {
		return nil, fmt.Errorf("failed to reserve sandbox name %q: %w", name, err)
	}
	defer func() {
		// Release the name if the function returns with an error.
		// When cleanupErr != nil, the name will be cleaned in sandbox_remove.
		if retErr != nil && cleanupErr == nil {
			c.sandboxNameIndex.ReleaseByName(name)
		}
	}()

	leaseSvc := c.client.LeasesService()
	ls, lerr := leaseSvc.Create(ctx, leases.WithID(id))
	if lerr != nil {
		return nil, fmt.Errorf("failed to create lease for sandbox name %q: %w", name, lerr)
	}
	defer func() {
		if retErr != nil {
			deferCtx, deferCancel := util.DeferContext()
			defer deferCancel()

			if derr := leaseSvc.Delete(deferCtx, ls); derr != nil {
				log.G(deferCtx).WithError(derr).Error("failed to delete lease during cleanup")
			}
		}
	}()

	var (
		err         error
		sandboxInfo = sb.Sandbox{ID: id}
	)

	ociRuntime, err := c.config.GetSandboxRuntime(config, r.GetRuntimeHandler())
	if err != nil {
		return nil, fmt.Errorf("unable to get OCI runtime for sandbox %q: %w", id, err)
	}

	sandboxInfo.Runtime.Name = ociRuntime.Type
	sandboxInfo.Sandboxer = ociRuntime.Sandboxer

	runtimeStart := time.Now()
	// Retrieve runtime options
	runtimeOpts, err := criconfig.GenerateRuntimeOptions(ociRuntime)
	if err != nil {
		return nil, fmt.Errorf("failed to generate sandbox runtime options: %w", err)
	}

	if runtimeOpts != nil {
		sandboxInfo.Runtime.Options, err = typeurl.MarshalAny(runtimeOpts)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal runtime options: %w", err)
		}
	}

	// Save sandbox name
	sandboxInfo.AddLabel("name", name)

	// Allocate the pod SELinux labels before the sandbox record is created, so that the
	// process label is part of the very first metadata write and is restored on recovery
	// without an extra store update. The sandbox implementation derives the labels it
	// needs from Metadata.ProcessLabel instead of minting its own.
	selinuxOpts := config.GetLinux().GetSecurityContext().GetSelinuxOptions()
	processLabel, mountLabel, err := initLabelsFromOpt(selinuxOpts)
	if err != nil {
		return nil, fmt.Errorf("failed to init selinux options %+v: %w", selinuxOpts, err)
	}
	// Hold a reservation on the MCS level of processLabel for the duration of this
	// call, so that a concurrent RunPodSandbox cannot be handed the same level while
	// this sandbox is still being set up.
	//
	// The reservation is refcounted per level by the shared label store, so it is
	// dropped unconditionally on return: by then sandboxStore.Add has either taken the
	// store's own reservation (which lives until the sandbox is deleted) or the sandbox
	// never made it into the store and the level is free again. Releasing through the
	// store rather than calling selinux.ReleaseLabel directly matters when the pod
	// pinned an explicit SELinux level that another live pod already uses: the level is
	// only really freed once the last holder lets go of it.
	if err := c.labels.Reserve(processLabel); err != nil {
		return nil, fmt.Errorf("failed to reserve selinux label %q: %w", processLabel, err)
	}
	defer c.labels.Release(processLabel)

	// Create initial internal sandbox object.
	sandbox := sandboxstore.NewSandbox(
		sandboxstore.Metadata{
			ID:             id,
			Name:           name,
			Config:         config,
			RuntimeHandler: r.GetRuntimeHandler(),
			ProcessLabel:   processLabel,
		},
		sandboxstore.Status{
			State:     sandboxstore.StateUnknown,
			CreatedAt: time.Now().UTC(),
		},
	)
	sandbox.Sandboxer = ociRuntime.Sandboxer

	if err := sandboxInfo.AddExtension(sandboxstore.MetadataKey, &sandbox.Metadata); err != nil {
		return nil, fmt.Errorf("unable to update extensions for sandbox %q: %w", id, err)
	}

	if _, err := c.client.SandboxStore().Create(ctx, sandboxInfo); err != nil {
		return nil, fmt.Errorf("failed to save sandbox metadata: %w", err)
	}
	if restoreRequested {
		policy := restoreintent.TargetPolicy{
			Namespace: constants.K8sContainerdNamespace,
			PodUID:    metadata.GetUid(),
			Attempt:   metadata.GetAttempt(),
			SandboxID: id,
			Digest:    restoreDigest,
		}
		if _, err := c.restoreSessions.Prepare(util.WithNamespace(ctx), policy); err != nil {
			return nil, err
		}
		defer func() {
			if retErr != nil {
				deferCtx, deferCancel := util.DeferContext()
				defer deferCancel()
				if err := c.restoreSessions.Delete(deferCtx, policy, ""); err != nil {
					log.G(deferCtx).WithError(err).Error("failed to delete restore session during sandbox cleanup")
				}
			}
		}()
		log.G(ctx).WithField("digest", restoreDigest).WithField("sandbox", id).Info("CRI VM restore sandbox prepared")
	}
	defer func() {
		if retErr != nil && cleanupErr == nil {
			cleanupErr = c.client.SandboxStore().Delete(ctx, id)
		}
	}()

	defer func() {
		// Put the sandbox into sandbox store when some resources fail to be cleaned.
		if retErr != nil && cleanupErr != nil {
			log.G(ctx).WithError(cleanupErr).Errorf("encountered an error cleaning up failed sandbox %q, marking sandbox state as SANDBOX_UNKNOWN", id)
			if err := c.sandboxStore.Add(sandbox); err != nil {
				log.G(ctx).WithError(err).Errorf("failed to add sandbox %+v into store", sandbox)
			}
		}
	}()

	// XXX: What we really want here is to call controller.Platform() and then check
	// platform.OS, but that is only populated after controller.Create() and that needs to be
	// done later (uses sandbox.NSPath that we will set just _after_ this).
	// So, lets check for the Linux section on the config, if that is populated, we assume the
	// platform is linux.
	// This is a hack, we should improve the controller interface to return the platform
	// earlier. But should work fine for this specific use.
	userNsEnabled := false
	if linux := config.GetLinux(); linux != nil {
		usernsOpts := linux.GetSecurityContext().GetNamespaceOptions().GetUsernsOptions()
		if usernsOpts != nil {
			switch mode := usernsOpts.GetMode(); mode {
			case runtime.NamespaceMode_POD:
				userNsEnabled = true
			case runtime.NamespaceMode_NODE:
			default:
				return nil, fmt.Errorf("unsupported user namespace mode %q: %w", mode, errdefs.ErrInvalidArgument)
			}
		}
	}

	// Setup the network namespace if host networking wasn't requested.
	if !hostNetwork(config) {
		span.AddEvent("setup pod network")
		netStart := time.Now()
		// If it is not in host network namespace then create a namespace and set the sandbox
		// handle. NetNSPath in sandbox metadata and NetNS is non empty only for non host network
		// namespaces. If the pod is in host network namespace then both are empty and should not
		// be used.
		var netnsMountDir = "/var/run/netns"
		if c.config.NetNSMountsUnderStateDir {
			netnsMountDir = filepath.Join(c.config.StateDir, "netns")
		}

		if !userNsEnabled {
			sandbox.NetNS, err = netns.NewNetNS(netnsMountDir)
		} else {
			usernsOpts := config.GetLinux().GetSecurityContext().GetNamespaceOptions().GetUsernsOptions()
			sandbox.NetNS, err = c.setupNetnsWithinUserns(netnsMountDir, usernsOpts)
		}
		if err != nil {
			return nil, fmt.Errorf("failed to create network namespace for sandbox %q: %w", id, err)
		}
		// Update network namespace in the store, which is used to generate the container's spec
		sandbox.NetNSPath = sandbox.NetNS.GetPath()
		defer func() {
			// Remove the network namespace only if all the resource cleanup is done
			if retErr != nil && cleanupErr == nil {
				if cleanupErr = sandbox.NetNS.Remove(); cleanupErr != nil {
					log.G(ctx).WithError(cleanupErr).Errorf("Failed to remove network namespace %s for sandbox %q", sandbox.NetNSPath, id)
					return
				}
				sandbox.NetNSPath = ""
			}
		}()

		if err := sandboxInfo.AddExtension(sandboxstore.MetadataKey, &sandbox.Metadata); err != nil {
			return nil, fmt.Errorf("unable to update extensions for sandbox %q: %w", id, err)
		}
		// Save sandbox metadata to store
		if sandboxInfo, err = c.client.SandboxStore().Update(ctx, sandboxInfo, "extensions"); err != nil {
			return nil, fmt.Errorf("unable to save sandbox %q to sandbox store: %w", id, err)
		}
		// Define this defer to teardownPodNetwork prior to the setupPodNetwork function call.
		// This is because in setupPodNetwork the resource is allocated even if it returns error, unlike other resource
		// creation functions.
		defer func() {
			// Remove the network namespace only if all the resource cleanup is done.
			if retErr != nil && cleanupErr == nil {
				deferCtx, deferCancel := util.DeferContext()
				defer deferCancel()
				// Teardown network if an error is returned.
				if cleanupErr = c.teardownPodNetwork(deferCtx, sandbox); cleanupErr != nil {
					log.G(ctx).WithError(cleanupErr).Errorf("Failed to destroy network for sandbox %q", id)

					// ignoring failed to destroy networks when we failed to setup networks
					if sandbox.CNIResult == nil {
						cleanupErr = nil
					}
				}

			}
		}()

		// Setup network for sandbox.
		// Certain VM based solutions like clear containers (Issue containerd/cri-containerd#524)
		// rely on the assumption that CRI shim will not be querying the network namespace to check the
		// network states such as IP.
		// In future runtime implementation should avoid relying on CRI shim implementation details.
		// In this case however caching the IP will add a subtle performance enhancement by avoiding
		// calls to network namespace of the pod to query the IP of the veth interface on every
		// SandboxStatus request.
		if err := c.setupPodNetwork(ctx, &sandbox); err != nil {
			return nil, fmt.Errorf("failed to setup network for sandbox %q: %w", id, err)
		}
		sandboxCreateNetworkTimer.UpdateSince(netStart)

		if err := sandboxInfo.AddExtension(sandboxstore.MetadataKey, &sandbox.Metadata); err != nil {
			return nil, fmt.Errorf("unable to update extensions for sandbox %q: %w", id, err)
		}

		// Save sandbox metadata to store
		if sandboxInfo, err = c.client.SandboxStore().Update(ctx, sandboxInfo, "extensions"); err != nil {
			return nil, fmt.Errorf("unable to save sandbox %q to sandbox store: %w", id, err)
		}
	}

	sandboxInfo.Config = buildSandboxConfig(&sandbox.Metadata, mountLabel, goruntime.GOOS == "linux")
	if goruntime.GOOS == "linux" {
		oomScoreAdj := sandboxOOMScoreAdj
		if c.config.RestrictOOMScoreAdj {
			if oomScoreAdj, err = customopts.RestrictOOMScoreAdj(oomScoreAdj); err != nil {
				return nil, fmt.Errorf("failed to get oom_score_adj of sandbox %q: %w", id, err)
			}
		}
		runcConfig := buildRuncSandboxConfig(config, &c.config, userns.RunningInUserNS(), int32(oomScoreAdj))
		// Shims ignore the extensions they do not recognize.
		if err := sandboxInfo.AddExtension(runcSandboxConfigKey, runcConfig); err != nil {
			return nil, fmt.Errorf("unable to update extensions for sandbox %q: %w", id, err)
		}
	}
	createOpts := []sb.CreateOpt{
		sb.WithOptions(config),
		sb.WithNetNSPath(sandbox.NetNSPath),
		sb.WithRuntimePath(ociRuntime.Path),
		sb.WithAnnotations(sandboxAnnotations(id, config, ociRuntime.PodAnnotations)),
	}
	if err := c.sandboxService.CreateSandbox(ctx, sandboxInfo, createOpts...); err != nil {
		return nil, fmt.Errorf("failed to create sandbox %q: %w", id, err)
	}

	// HACK: Ensure pause container image is present before starting the sandbox.
	// Ideally, this should be called from the sandbox implementation itself, but it's
	// challenging to decouple CRI image APIs and controller, as a lot of information
	// needs to be pulled from various sources in order to make pull backward compatible
	// with previous implementations. Additionally, the Image Service relies on an
	// in-memory image store to store image metadata, making it challenging to pull images
	// just via containerd client. Since most runtime implementations rely on pause
	// containers anyway, the CRI layer will pre-pull the pause container to guarantee
	// it exists (even though it's counter to the purpose of the sandbox API). This may
	// be removed/deprecated in the distant future, if we decide to remove pause containers.
	//
	// Runtimes set disable_pause_image_pull = true to tell the CRI layer that they manage
	// pause image availability on their own (e.g. shim sandboxers).
	if !ociRuntime.DisablePauseImagePull {
		if err := c.ensurePauseImageExists(ctx, r.GetConfig(), r.GetRuntimeHandler()); err != nil {
			return nil, err
		}
	} else {
		log.G(ctx).Debugf("Skipping pause image pull for runtime handler %q (type=%q, sandboxer=%q, disable_pause_image_pull=true)",
			r.GetRuntimeHandler(), ociRuntime.Type, ociRuntime.Sandboxer)
	}

	ctrl, err := c.sandboxService.StartSandbox(ctx, sandbox.Sandboxer, id)
	if err != nil {
		if cerr, ok := errors.AsType[podsandbox.CleanupErr](err); ok {
			cleanupErr = fmt.Errorf("failed to cleanup sandbox: %w", cerr)

			// Strip last error as cleanup error to handle separately
			if merr, ok := err.(interface{ Unwrap() []error }); ok {
				if errs := merr.Unwrap(); len(errs) > 0 {
					err = errs[0]
				}
			}
		}
		return nil, fmt.Errorf("failed to start sandbox %q: %w", id, err)
	}

	// Shutdown the sandbox if we fail before adding it to store.
	rollbackSandbox := true
	defer func() {
		if retErr != nil && rollbackSandbox {
			deferCtx, deferCancel := util.DeferContext()
			defer deferCancel()
			cleanupErr = c.sandboxService.ShutdownSandbox(deferCtx, sandbox.Sandboxer, id)
		}
	}()

	if ctrl.Address != "" {
		sandbox.Endpoint = sandboxstore.Endpoint{
			Version: ctrl.Version,
			Address: ctrl.Address,
		}
	}

	// CRI owns the pod SELinux label; a label from the controller is ignored.
	if l := ctrl.Labels["selinux_label"]; l != "" && l != sandbox.ProcessLabel {
		log.G(ctx).WithFields(log.Fields{
			"sandbox":          id,
			"controller_label": l,
			"selinux_label":    sandbox.ProcessLabel,
		}).Warn("ignoring the SELinux label returned by the sandbox controller, using the label allocated by CRI")
	}

	sandboxInfo.Labels = ctrl.Labels
	sandboxInfo.Spec = ctrl.Spec
	sandboxInfo.Attachments = ctrl.Attachments

	sandbox.CreatedAt = ctrl.CreatedAt
	if err := sandboxInfo.AddExtension(sandboxstore.MetadataKey, &sandbox.Metadata); err != nil {
		return nil, fmt.Errorf("unable to save sandbox %q to store: %w", id, err)
	}

	if sandboxInfo, err = c.client.SandboxStore().Update(ctx, sandboxInfo, "extensions", "spec", "labels", "config", "attachments"); err != nil {
		return nil, fmt.Errorf("unable to save sandbox %q to sandbox store: %w", id, err)
	}
	if sandbox.Attachments, err = sandboxAttachments(sandboxInfo, ctrl.Pid); err != nil {
		return nil, err
	}

	if err := sandbox.Status.Update(func(status sandboxstore.Status) (sandboxstore.Status, error) {
		status.Pid = ctrl.Pid // NRI reads the pid from status during RunPodSandbox hook
		status.CreatedAt = ctrl.CreatedAt
		return status, nil
	}); err != nil {
		return nil, fmt.Errorf("failed to update sandbox pid: %w", err)
	}

	defer c.nri.BlockPluginSync().Unblock()

	err = c.nri.RunPodSandbox(ctx, &sandbox)
	if err != nil {
		return nil, fmt.Errorf("NRI RunPodSandbox failed: %w", err)
	}

	defer func() {
		if retErr != nil {
			deferCtx, deferCancel := util.DeferContext()
			defer deferCancel()
			c.nri.RemovePodSandbox(deferCtx, &sandbox)
		}
	}()

	if err := sandbox.Status.Update(func(status sandboxstore.Status) (sandboxstore.Status, error) {
		// Set the pod sandbox as ready after successfully start sandbox container.
		status.State = sandboxstore.StateReady
		return status, nil
	}); err != nil {
		return nil, fmt.Errorf("failed to update sandbox status: %w", err)
	}

	// Add sandbox into sandbox store in INIT state.
	if err := c.sandboxStore.Add(sandbox); err != nil {
		return nil, fmt.Errorf("failed to add sandbox %+v into store: %w", sandbox, err)
	}
	// We no longer need to stop sandbox with a cleanup defer since it is in the store.
	rollbackSandbox = false

	// Send CONTAINER_CREATED event with both ContainerId and SandboxId equal to SandboxId.
	// Note that this has to be done after sandboxStore.Add() because we need to get
	// SandboxStatus from the store and include it in the event.
	c.generateAndSendContainerEvent(ctx, id, id, runtime.ContainerEventType_CONTAINER_CREATED_EVENT)

	exitCh, err := c.sandboxService.WaitSandbox(util.NamespacedContext(), sandbox.Sandboxer, id)
	if err != nil {
		return nil, fmt.Errorf("failed to wait sandbox %s: %v", id, err)
	}

	// start the monitor after adding sandbox into the store, this ensures
	// that sandbox is in the store, when event monitor receives the TaskExit event.
	//
	// TaskOOM from containerd may come before sandbox is added to store,
	// but we don't care about sandbox TaskOOM right now, so it is fine.
	c.startSandboxExitMonitor(context.Background(), id, exitCh)

	// Send CONTAINER_STARTED event with ContainerId equal to SandboxId.
	c.generateAndSendContainerEvent(ctx, id, id, runtime.ContainerEventType_CONTAINER_STARTED_EVENT)

	sandboxRuntimeCreateTimer.WithValues(ociRuntime.Type).UpdateSince(runtimeStart)

	return &runtime.RunPodSandboxResponse{PodSandboxId: id}, nil
}

func (c *criService) ensurePauseImageExists(ctx context.Context, config *runtime.PodSandboxConfig, runtimeHandler string) error {
	imageConfig := c.ImageService.Config()

	ref := criconfig.DefaultSandboxImage

	if img, ok := imageConfig.PinnedImages["sandbox"]; ok && img != "" {
		ref = img
	}

	_, err := c.ImageService.LocalResolve(ref)
	if err == nil {
		return nil
	} else if !errdefs.IsNotFound(err) {
		return fmt.Errorf("failed to get image %q: %w", ref, err)
	}

	_, err = c.ImageService.PullImage(ctx, ref, nil, config, runtimeHandler)
	if err != nil {
		return fmt.Errorf("failed to pull image %q: %w", ref, err)
	}

	return nil
}

// sandboxAnnotations returns the annotations to pass to the sandbox
// controller: the pod annotations that match the runtime's pod_annotations
// list, then the CRI annotations of the sandbox. The CRI annotations are set
// last, so that a pod annotation cannot replace them.
func sandboxAnnotations(id string, config *runtime.PodSandboxConfig, runtimePodAnnotations []string) map[string]string {
	result := util.GetPassthroughAnnotations(config.GetAnnotations(), runtimePodAnnotations)
	maps.Copy(result, annotations.DefaultCRIAnnotations(id, "", "", config, true))
	// Only the podsandbox controller has a sandbox image, and it sets the
	// annotation on the pause container itself.
	delete(result, annotations.SandboxImageName)
	return result
}

// getNetworkPlugin returns the network plugin to be used by the runtime class
// defaults to the global CNI options in the CRI config
func (c *criService) getNetworkPlugin(runtimeClass string) cni.CNI {
	if c.netPlugin == nil {
		return nil
	}
	i, ok := c.netPlugin[runtimeClass]
	if !ok {
		if i, ok = c.netPlugin[defaultNetworkPlugin]; !ok {
			return nil
		}
	}
	return i
}

// setupPodNetwork setups up the network for a pod
func (c *criService) setupPodNetwork(ctx context.Context, sandbox *sandboxstore.Sandbox) (retErr error) {
	ctx, span := tracing.StartSpan(ctx, tracing.Name("cni", "setup_pod_network"),
		tracing.WithNamespace(ctx),
	)
	defer span.End()
	defer func() {
		if retErr != nil {
			span.RecordError(retErr)
		}
	}()

	var (
		id        = sandbox.ID
		config    = sandbox.Config
		path      = sandbox.NetNSPath
		netPlugin = c.getNetworkPlugin(sandbox.RuntimeHandler)
		err       error
		result    *cni.Result
	)

	// Add tracing attributes
	span.SetAttributes(
		tracing.Attribute("sandbox.id", id),
		tracing.Attribute("netns.path", path),
		tracing.Attribute("runtime.handler", sandbox.RuntimeHandler),
	)

	if isNetworkIsolated(config) {
		log.G(ctx).WithField("podsandboxid", id).Debugf("skipping cni setup for network-isolated sandbox")

		if err := c.bringUpLoopback(path); err != nil {
			return fmt.Errorf("unable to set lo to up: %w", err)
		}
		return nil
	}
	if netPlugin == nil {
		return errors.New("cni config not initialized")
	}
	if c.config.UseInternalLoopback {
		if err := c.bringUpLoopback(path); err != nil {
			return fmt.Errorf("unable to set lo to up: %w", err)
		}
	}
	opts, err := cniNamespaceOpts(id, config)
	if err != nil {
		return fmt.Errorf("get cni namespace options: %w", err)
	}
	log.G(ctx).WithField("podsandboxid", id).Debugf("begin cni setup")
	netStart := time.Now()

	span.AddEvent("cni.setup.start")
	if c.config.CniConfig.NetworkPluginSetupSerially {
		result, err = netPlugin.SetupSerially(ctx, id, path, opts...)
	} else {
		result, err = netPlugin.Setup(ctx, id, path, opts...)
	}
	networkPluginOperations.WithValues(networkSetUpOp).Inc()
	networkPluginOperationsLatency.WithValues(networkSetUpOp).UpdateSince(netStart)
	if err != nil {
		networkPluginOperationsErrors.WithValues(networkSetUpOp).Inc()
		return err
	}

	span.AddEvent("cni.setup.complete")
	logDebugCNIResult(ctx, id, result)
	// Check if the default interface has IP config
	if configs, ok := result.Interfaces[defaultIfName]; ok && len(configs.IPConfigs) > 0 {
		sandbox.IP, sandbox.AdditionalIPs = selectPodIPs(ctx, configs.IPConfigs, c.config.IPPreference)
		sandbox.CNIResult = result

		// Add IP information to span
		span.SetAttributes(
			tracing.Attribute("sandbox.ip", sandbox.IP),
			tracing.Attribute("sandbox.additional_ips.count", len(sandbox.AdditionalIPs)),
		)
		return nil
	}
	return fmt.Errorf("failed to find network info for sandbox %q", id)
}

// cniNamespaceOpts get CNI namespace options from sandbox config.
func cniNamespaceOpts(id string, config *runtime.PodSandboxConfig) ([]cni.NamespaceOpts, error) {
	opts := []cni.NamespaceOpts{
		cni.WithLabels(toCNILabels(id, config)),
		cni.WithCapability(annotations.PodAnnotations, config.Annotations),
	}

	portMappings := toCNIPortMappings(config.GetPortMappings())
	if len(portMappings) > 0 {
		opts = append(opts, cni.WithCapabilityPortMap(portMappings))
	}

	// Will return an error if the bandwidth limitation has the wrong unit
	// or an unreasonable value see validateBandwidthIsReasonable()
	bandWidth, err := toCNIBandWidth(config.Annotations)
	if err != nil {
		return nil, err
	}
	if bandWidth != nil {
		opts = append(opts, cni.WithCapabilityBandWidth(*bandWidth))
	}

	dns := toCNIDNS(config.GetDnsConfig())
	if dns != nil {
		opts = append(opts, cni.WithCapabilityDNS(*dns))
	}

	if cgroup := config.GetLinux().GetCgroupParent(); cgroup != "" {
		opts = append(opts, cni.WithCapabilityCgroupPath(cgroup))
	}

	return opts, nil
}

// toCNILabels adds pod metadata into CNI labels.
func toCNILabels(id string, config *runtime.PodSandboxConfig) map[string]string {
	return map[string]string{
		"K8S_POD_NAMESPACE":          config.GetMetadata().GetNamespace(),
		"K8S_POD_NAME":               config.GetMetadata().GetName(),
		"K8S_POD_INFRA_CONTAINER_ID": id,
		"K8S_POD_UID":                config.GetMetadata().GetUid(),
		"IgnoreUnknown":              "1",
	}
}

// toCNIBandWidth converts CRI annotations to CNI bandwidth.
func toCNIBandWidth(annotations map[string]string) (*cni.BandWidth, error) {
	ingress, egress, err := bandwidth.ExtractPodBandwidthResources(annotations)
	if err != nil {
		return nil, fmt.Errorf("reading pod bandwidth annotations: %w", err)
	}

	if ingress == nil && egress == nil {
		return nil, nil
	}

	bandWidth := &cni.BandWidth{}

	if ingress != nil {
		bandWidth.IngressRate = uint64(ingress.Value())
		bandWidth.IngressBurst = math.MaxUint32
	}

	if egress != nil {
		bandWidth.EgressRate = uint64(egress.Value())
		bandWidth.EgressBurst = math.MaxUint32
	}

	return bandWidth, nil
}

// toCNIPortMappings converts CRI port mappings to CNI.
func toCNIPortMappings(criPortMappings []*runtime.PortMapping) []cni.PortMapping {
	var portMappings []cni.PortMapping
	for _, mapping := range criPortMappings {
		if mapping.HostPort <= 0 {
			continue
		}
		portMappings = append(portMappings, cni.PortMapping{
			HostPort:      mapping.HostPort,
			ContainerPort: mapping.ContainerPort,
			Protocol:      strings.ToLower(mapping.Protocol.String()),
			HostIP:        mapping.HostIp,
		})
	}
	return portMappings
}

// toCNIDNS converts CRI DNSConfig to CNI.
func toCNIDNS(dns *runtime.DNSConfig) *cni.DNS {
	if dns == nil {
		return nil
	}
	return &cni.DNS{
		Servers:  dns.GetServers(),
		Searches: dns.GetSearches(),
		Options:  dns.GetOptions(),
	}
}

// selectPodIPs select an ip from the ip list.
func selectPodIPs(ctx context.Context, configs []*cni.IPConfig, preference string) (string, []string) {
	if len(configs) == 1 {
		return ipString(configs[0]), nil
	}
	toStrings := func(ips []*cni.IPConfig) (o []string) {
		for _, i := range ips {
			o = append(o, ipString(i))
		}
		return o
	}
	var extra []string
	switch preference {
	default:
		if preference != "ipv4" && preference != "" {
			log.G(ctx).WithField("ip_pref", preference).Warn("invalid ip_pref, falling back to ipv4")
		}
		for i, ip := range configs {
			if ip.IP.To4() != nil {
				return ipString(ip), append(extra, toStrings(configs[i+1:])...)
			}
			extra = append(extra, ipString(ip))
		}
	case "ipv6":
		for i, ip := range configs {
			if ip.IP.To4() == nil {
				return ipString(ip), append(extra, toStrings(configs[i+1:])...)
			}
			extra = append(extra, ipString(ip))
		}
	case "cni":
		// use func default return
	}

	all := toStrings(configs)
	return all[0], all[1:]
}

func ipString(ip *cni.IPConfig) string {
	return ip.IP.String()
}

func logDebugCNIResult(ctx context.Context, sandboxID string, result *cni.Result) {
	if log.GetLevel() < log.DebugLevel {
		return
	}
	cniResult, err := json.Marshal(result)
	if err != nil {
		log.G(ctx).WithField("podsandboxid", sandboxID).WithError(err).Errorf("Failed to marshal CNI result: %v", err)
		return
	}
	log.G(ctx).WithField("podsandboxid", sandboxID).Debugf("cni result: %s", string(cniResult))
}
