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

package nri

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"

	eventtypes "github.com/containerd/containerd/api/events"
	apitypes "github.com/containerd/containerd/api/types"
	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/internal/cri/annotations"
	"github.com/containerd/containerd/v2/internal/cri/constants"
	cstore "github.com/containerd/containerd/v2/internal/cri/store/container"
	sstore "github.com/containerd/containerd/v2/internal/cri/store/sandbox"
	ctrdutil "github.com/containerd/containerd/v2/internal/cri/util"
	"github.com/containerd/containerd/v2/internal/ocispec"
	"github.com/containerd/containerd/v2/pkg/blockio"
	cdispec "github.com/containerd/containerd/v2/pkg/cdi"
	"github.com/containerd/containerd/v2/pkg/protobuf"
	"github.com/containerd/errdefs"
	"github.com/containerd/log"
	"github.com/containerd/typeurl/v2"
	runtimespec "github.com/opencontainers/runtime-spec/specs-go"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/containerd/containerd/v2/internal/nri"
	"github.com/containerd/nri/pkg/api"
	nrigen "github.com/containerd/nri/pkg/runtime-tools/generate"
)

type API struct {
	cri CRIImplementation
	nri nri.API
}

func NewAPI(nri nri.API, cri CRIImplementation) *API {
	return &API{
		nri: nri,
		cri: cri,
	}
}

func (a *API) IsDisabled() bool {
	return a == nil || a.nri == nil || !a.nri.IsEnabled()
}

func (a *API) IsEnabled() bool { return !a.IsDisabled() }

func (a *API) Register() error {
	if a.IsDisabled() {
		return nil
	}

	nri.RegisterDomain(a)

	return a.nri.Start()
}

//
// CRI-NRI lifecycle hook interface
//
// These functions are used to hook NRI into the processing of
// the corresponding CRI lifecycle events using the common NRI
// interface.
//

func (a *API) RunPodSandbox(ctx context.Context, criPod *sstore.Sandbox) error {
	if a.IsDisabled() {
		return nil
	}

	pod := a.nriPodSandbox(criPod)
	err := a.nri.RunPodSandbox(ctx, pod)

	if err != nil {
		a.nri.StopPodSandbox(ctx, pod)
		a.nri.RemovePodSandbox(ctx, pod)
	}

	return err
}

func (a *API) UpdatePodSandboxResources(ctx context.Context, criPod *sstore.Sandbox, overhead *cri.LinuxContainerResources, req *cri.LinuxContainerResources) error {
	if a.IsDisabled() {
		return nil
	}

	pod := a.nriPodSandbox(criPod)
	err := a.nri.UpdatePodSandbox(ctx, pod, fromCRILinuxResources(overhead), fromCRILinuxResources(req))

	return err
}

func (a *API) PostUpdatePodSandboxResources(ctx context.Context, criPod *sstore.Sandbox) error {
	if a.IsDisabled() {
		return nil
	}

	pod := a.nriPodSandbox(criPod)
	err := a.nri.PostUpdatePodSandbox(ctx, pod)

	return err
}

func (a *API) StopPodSandbox(ctx context.Context, criPod *sstore.Sandbox) error {
	if a.IsDisabled() {
		return nil
	}

	pod := a.nriPodSandbox(criPod)
	err := a.nri.StopPodSandbox(ctx, pod)

	return err
}

func (a *API) RemovePodSandbox(ctx context.Context, criPod *sstore.Sandbox) error {
	if a.IsDisabled() {
		return nil
	}

	pod := a.nriPodSandbox(criPod)

	err := a.nri.RemovePodSandbox(ctx, pod)

	return err
}

func (a *API) CreateContainer(ctx context.Context, ctrs *containers.Container, spec *runtimespec.Spec) (*api.ContainerAdjustment, error) {
	ctr := a.nriContainer(ctrs, withContainerSpec(spec))

	criPod, err := a.cri.SandboxStore().Get(ctr.GetPodSandboxID())
	if err != nil {
		return nil, err
	}

	pod := a.nriPodSandbox(&criPod)

	adjust, err := a.nri.CreateContainer(ctx, pod, ctr)

	return adjust, err
}

func (a *API) PostCreateContainer(ctx context.Context, criPod *sstore.Sandbox, criCtr *cstore.Container) error {
	if a.IsDisabled() {
		return nil
	}

	pod := a.nriPodSandbox(criPod)
	ctr := a.nriContainer(criCtr)

	err := a.nri.PostCreateContainer(ctx, pod, ctr)

	return err
}

func (a *API) StartContainer(ctx context.Context, criPod *sstore.Sandbox, criCtr *cstore.Container) error {
	if a.IsDisabled() {
		return nil
	}

	pod := a.nriPodSandbox(criPod)
	ctr := a.nriContainer(criCtr)

	err := a.nri.StartContainer(ctx, pod, ctr)

	return err
}

func (a *API) PostStartContainer(ctx context.Context, criPod *sstore.Sandbox, criCtr *cstore.Container) error {
	if a.IsDisabled() {
		return nil
	}

	pod := a.nriPodSandbox(criPod)
	ctr := a.nriContainer(criCtr)

	err := a.nri.PostStartContainer(ctx, pod, ctr)

	return err
}

func (a *API) UpdateContainerResources(ctx context.Context, criPod *sstore.Sandbox, criCtr *cstore.Container, req *cri.LinuxContainerResources) (*cri.LinuxContainerResources, error) {
	if a.IsDisabled() {
		return nil, nil
	}

	const noOomAdj = 0

	pod := a.nriPodSandbox(criPod)
	ctr := a.nriContainer(criCtr)

	r, err := a.nri.UpdateContainer(ctx, pod, ctr, fromCRILinuxResources(req))
	if err != nil {
		return nil, err
	}

	return toCRIResources(r, noOomAdj), nil
}

func (a *API) PostUpdateContainerResources(ctx context.Context, criPod *sstore.Sandbox, criCtr *cstore.Container) error {
	if a.IsDisabled() {
		return nil
	}

	pod := a.nriPodSandbox(criPod)
	ctr := a.nriContainer(criCtr)

	err := a.nri.PostUpdateContainer(ctx, pod, ctr)

	return err
}

func (a *API) StopContainer(ctx context.Context, criPod *sstore.Sandbox, criCtr *cstore.Container) error {
	if a.IsDisabled() {
		return nil
	}

	ctr := a.nriContainer(criCtr)

	if criPod == nil || criPod.ID == "" {
		criPod = &sstore.Sandbox{
			Metadata: sstore.Metadata{
				ID: ctr.GetPodSandboxID(),
			},
		}
	}
	pod := a.nriPodSandbox(criPod)

	err := a.nri.StopContainer(ctx, pod, ctr)

	return err
}

func (a *API) NotifyContainerExit(ctx context.Context, criCtr *cstore.Container, e *eventtypes.TaskExit) {
	if a.IsDisabled() {
		return
	}

	ctr := a.nriContainer(criCtr, withExitEvent(e))

	criPod, _ := a.cri.SandboxStore().Get(ctr.GetPodSandboxID())
	if criPod.ID == "" {
		criPod = sstore.Sandbox{
			Metadata: sstore.Metadata{
				ID: ctr.GetPodSandboxID(),
			},
		}
	}
	pod := a.nriPodSandbox(&criPod)

	a.nri.NotifyContainerExit(ctx, pod, ctr)
}

func (a *API) RemoveContainer(ctx context.Context, criPod *sstore.Sandbox, criCtr *cstore.Container) error {
	if a.IsDisabled() {
		return nil
	}

	pod := a.nriPodSandbox(criPod)
	ctr := a.nriContainer(criCtr)

	err := a.nri.RemoveContainer(ctx, pod, ctr)

	return err
}

func (a *API) UndoCreateContainer(ctx context.Context, criPod *sstore.Sandbox, id string, spec *runtimespec.Spec) {
	if a.IsDisabled() {
		return
	}

	pod := a.nriPodSandbox(criPod)
	ctr := a.nriContainer(&containers.Container{ID: id}, withContainerSpec(spec))

	err := a.nri.StopContainer(ctx, pod, ctr)
	if err != nil {
		log.G(ctx).WithError(err).Error("container creation undo (stop) failed")
	}

	err = a.nri.RemoveContainer(ctx, pod, ctr)
	if err != nil {
		log.G(ctx).WithError(err).Error("container creation undo (remove) failed")
	}
}

func (a *API) WithContainerAdjustment() containerd.NewContainerOpts {
	if a.IsDisabled() {
		return func(context.Context, *containerd.Client, *containers.Container) error {
			return nil
		}
	}

	generatorOptions := []nrigen.GeneratorOption{
		// resource checker
		nrigen.WithResourceChecker(
			func(r *runtimespec.LinuxResources) error {
				if r != nil {
					if a.cri.Config().DisableHugetlbController {
						r.HugepageLimits = nil
					}
				}
				return nil
			},
		),
		// RDT class resolver
		nrigen.WithRdtResolver(
			func(className string) (*runtimespec.LinuxIntelRdt, error) {
				if className == "" {
					return nil, nil
				}
				return &runtimespec.LinuxIntelRdt{
					ClosID: className,
				}, nil
			},
		),
		// Block I/O throttling class resolver
		nrigen.WithBlockIOResolver(
			func(className string) (*runtimespec.LinuxBlockIO, error) {
				if className == "" {
					return nil, nil
				}
				blockIO, err := blockio.ClassNameToLinuxOCI(className)
				if err != nil {
					return nil, err
				}
				return blockIO, nil
			},
		),
		// CDI injector
		nrigen.WithCDIDeviceInjector(
			func(s *runtimespec.Spec, devices []string) error {
				return cdispec.WithCDIDevices(devices...)(context.TODO(), nil, nil, s)
			},
		),
	}

	return func(ctx context.Context, _ *containerd.Client, c *containers.Container) error {
		spec := &runtimespec.Spec{}
		if err := json.Unmarshal(c.Spec.GetValue(), spec); err != nil {
			return fmt.Errorf("failed to unmarshal container OCI Spec for NRI: %w", err)
		}

		adjust, err := a.CreateContainer(ctx, c, spec)
		if err != nil {
			return fmt.Errorf("failed to get NRI adjustment for container: %w", err)
		}
		if adjust == nil {
			return nil
		}

		ngen := nrigen.SpecGenerator(newSpecGen(spec), generatorOptions...)

		err = ngen.Adjust(adjust)
		if err != nil {
			return fmt.Errorf("failed to NRI-adjust container Spec: %w", err)
		}

		adjusted, err := ocispec.Marshal(spec)
		if err != nil {
			return fmt.Errorf("failed to marshal NRI-adjusted Spec: %w", err)
		}

		c.Spec = adjusted
		return nil
	}
}

func (a *API) WithContainerExit(criCtr *cstore.Container, e *eventtypes.TaskExit) containerd.ProcessDeleteOpts {
	if a.IsDisabled() {
		return func(_ context.Context, _ containerd.Process) error {
			return nil
		}
	}

	return func(_ context.Context, _ containerd.Process) error {
		a.NotifyContainerExit(context.Background(), criCtr, e)
		return nil
	}
}

type PluginSyncBlock = nri.PluginSyncBlock

func (a *API) BlockPluginSync() *PluginSyncBlock {
	if a.IsDisabled() {
		return nil
	}
	return a.nri.BlockPluginSync()
}

//
// NRI-CRI 'domain' interface
//
// These functions are used to interface CRI pods and containers
// from the common NRI interface. They implement pod and container
// discovery, lookup and updating of container parameters.
//

const (
	nriDomain = constants.K8sContainerdNamespace
)

func (a *API) GetName() string {
	return nriDomain
}

func (a *API) ListPodSandboxes() []nri.PodSandbox {
	pods := []nri.PodSandbox{}
	for _, pod := range a.cri.SandboxStore().List() {
		if pod.Status.Get().State != sstore.StateUnknown {
			pod := pod
			pods = append(pods, a.nriPodSandbox(&pod))
		}
	}
	return pods
}

func (a *API) ListContainers() []nri.Container {
	containers := []nri.Container{}
	for _, ctr := range a.cri.ContainerStore().List() {
		switch ctr.Status.Get().State() {
		case cri.ContainerState_CONTAINER_EXITED:
			continue
		case cri.ContainerState_CONTAINER_UNKNOWN:
			continue
		}
		containers = append(containers, a.nriContainer(&ctr))
	}
	return containers
}

func (a *API) GetPodSandbox(id string) (nri.PodSandbox, bool) {
	pod, err := a.cri.SandboxStore().Get(id)
	if err != nil {
		return nil, false
	}

	return a.nriPodSandbox(&pod), true
}

func (a *API) GetContainer(id string) (nri.Container, bool) {
	ctr, err := a.cri.ContainerStore().Get(id)
	if err != nil {
		return nil, false
	}

	return a.nriContainer(&ctr), true
}

func (a *API) UpdateContainer(ctx context.Context, u *api.ContainerUpdate) error {
	ctr, err := a.cri.ContainerStore().Get(u.ContainerId)
	if err != nil {
		return nil
	}

	err = ctr.Status.UpdateSync(
		func(status cstore.Status) (cstore.Status, error) {
			criReq := &cri.UpdateContainerResourcesRequest{
				ContainerId: u.ContainerId,
				Linux:       toCRIResources(u.GetLinux().GetResources(), 0),
			}
			newStatus, err := a.cri.UpdateContainerResources(ctx, ctr, criReq, status)
			return newStatus, err
		},
	)
	if err != nil {
		if !u.IgnoreFailure {
			return err
		}
	}

	return nil
}

func (a *API) EvictContainer(ctx context.Context, e *api.ContainerEviction) error {
	ctr, err := a.cri.ContainerStore().Get(e.ContainerId)
	if err != nil {
		return nil
	}
	err = a.cri.StopContainer(ctx, ctr, 0)
	if err != nil {
		return err
	}

	return nil
}

//
// NRI integration wrapper for CRI Pods
//

type criPodSandbox struct {
	*sstore.Sandbox
	spec *runtimespec.Spec
	pid  uint32
}

func (a *API) nriPodSandbox(pod *sstore.Sandbox) *criPodSandbox {
	criPod := &criPodSandbox{
		Sandbox: pod,
		spec:    &runtimespec.Spec{},
	}

	if pod == nil {
		return criPod
	}

	criPod.pid = pod.Status.Get().Pid

	sandboxInfo, err := a.cri.SandboxMetadataStore().Get(ctrdutil.NamespacedContext(), pod.ID)
	if err != nil {
		if !errdefs.IsNotFound(err) {
			log.L.WithError(err).Errorf("failed to get sandbox metadata for pod %s", pod.ID)
		}
		return criPod
	}

	if sandboxInfo.Spec != nil {
		if err := typeurl.UnmarshalTo(sandboxInfo.Spec, criPod.spec); err != nil {
			log.L.WithError(err).Errorf("failed to unmarshal sandbox spec for pod %s", pod.ID)
		}
	}

	return criPod
}

func (p *criPodSandbox) GetDomain() string {
	return nriDomain
}

func (p *criPodSandbox) GetID() string {
	if p.Sandbox == nil {
		return ""
	}
	return p.ID
}

func (p *criPodSandbox) GetName() string {
	if p.Sandbox == nil {
		return ""
	}
	return p.Config.GetMetadata().GetName()
}

func (p *criPodSandbox) GetUID() string {
	if p.Sandbox == nil {
		return ""
	}
	return p.Config.GetMetadata().GetUid()
}

func (p *criPodSandbox) GetNamespace() string {
	if p.Sandbox == nil {
		return ""
	}
	return p.Config.GetMetadata().GetNamespace()
}

func (p *criPodSandbox) GetAnnotations() map[string]string {
	if p.Sandbox == nil {
		return nil
	}

	merged := maps.Clone(p.Config.GetAnnotations())
	if merged == nil {
		merged = map[string]string{}
	}
	if len(p.spec.Annotations) == 0 {
		// A sandbox without a spec still reports the annotations that CRI
		// generates for a pod.
		maps.Copy(merged, annotations.DefaultCRIAnnotations(p.ID, "", "", p.Config, true))
		delete(merged, annotations.SandboxImageName)
	}
	maps.Copy(merged, p.spec.Annotations)

	return merged
}

func (p *criPodSandbox) GetLabels() map[string]string {
	if p.Sandbox == nil {
		return nil
	}

	labels := maps.Clone(p.Config.GetLabels())
	if labels == nil {
		labels = make(map[string]string)
	}

	return labels
}

func (p *criPodSandbox) GetRuntimeHandler() string {
	if p.Sandbox == nil {
		return ""
	}
	return p.RuntimeHandler
}

func (p *criPodSandbox) GetLinuxPodSandbox() nri.LinuxPodSandbox {
	return p
}

func (p *criPodSandbox) GetLinuxNamespaces() []*api.LinuxNamespace {
	if p.Sandbox == nil {
		return nil
	}

	var namespaces []*api.LinuxNamespace
	if p.spec.Linux != nil {
		namespaces = api.FromOCILinuxNamespaces(p.spec.Linux.Namespaces)
	} else {
		// A sandbox without a spec reports its namespaces in the
		// attachments.
		for _, ns := range p.Attachments.GetLinuxNamespaces() {
			if ns.GetScope() != apitypes.LinuxNamespace_SCOPE_NODE {
				namespaces = append(namespaces, &api.LinuxNamespace{Type: ns.GetType(), Path: ns.GetPath()})
			}
		}
	}

	// Filter out stale network namespaces (netns is torn down before RemovePodSandbox).
	return slices.DeleteFunc(namespaces, func(ns *api.LinuxNamespace) bool {
		if ns.GetType() != "network" {
			return false
		}
		if ns.GetPath() == "" {
			return true
		}
		_, err := os.Stat(ns.GetPath())
		return err != nil && errors.Is(err, os.ErrNotExist)
	})
}

func (p *criPodSandbox) GetPodLinuxOverhead() *api.LinuxResources {
	if p.Sandbox == nil {
		return nil
	}
	return fromCRILinuxResources(p.Config.GetLinux().GetOverhead())
}
func (p *criPodSandbox) GetPodLinuxResources() *api.LinuxResources {
	if p.Sandbox == nil {
		return nil
	}
	return fromCRILinuxResources(p.Config.GetLinux().GetResources())
}

func (p *criPodSandbox) GetLinuxResources() *api.LinuxResources {
	if p.spec.Linux == nil {
		return nil
	}
	return api.FromOCILinuxResources(p.spec.Linux.Resources, nil)
}

func (p *criPodSandbox) GetCgroupParent() string {
	if p.Sandbox == nil {
		return ""
	}
	return p.Config.GetLinux().GetCgroupParent()
}

func (p *criPodSandbox) GetCgroupsPath() string {
	if p.spec.Linux == nil {
		return ""
	}
	return p.spec.Linux.CgroupsPath
}

func (p *criPodSandbox) GetPid() uint32 {
	return p.pid
}

func (p *criPodSandbox) GetIPs() []string {
	// IP and AdditionalIPs are promoted fields from the embedded Sandbox struct.
	if p.Sandbox == nil || p.IP == "" {
		return nil
	}
	ips := append([]string{p.IP}, p.AdditionalIPs...)
	return ips
}

//
// NRI integration wrapper for CRI Containers
//

type criContainerOption func(*criContainer)

func withContainerSpec(spec *runtimespec.Spec) criContainerOption {
	return func(c *criContainer) {
		c.spec = spec
	}
}

func withExitEvent(e *eventtypes.TaskExit) criContainerOption {
	return func(c *criContainer) {
		c.exit = e
	}
}

type criContainer struct {
	api  *API
	ctrs *containers.Container
	spec *runtimespec.Spec
	meta *cstore.Metadata
	pid  uint32
	exit *eventtypes.TaskExit
}

func (a *API) nriContainer(ctr any, opts ...criContainerOption) *criContainer {
	criCtr := &criContainer{}
	for _, o := range opts {
		o(criCtr)
	}
	criCtr.api = a

	switch c := ctr.(type) {
	case *cstore.Container:
		ctx := ctrdutil.NamespacedContext()
		pid := uint32(0)
		ctrd := c.Container
		ctrs, err := ctrd.Info(ctx, containerd.WithoutRefreshedMetadata)
		if err != nil {
			log.L.WithError(err).Errorf("failed to get info for container %s", ctrd.ID())
		}
		spec, err := ctrd.Spec(ctx)
		if err != nil {
			log.L.WithError(err).Errorf("failed to get OCI Spec for container %s", ctrd.ID())
			spec = &runtimespec.Spec{}
		}
		task, err := ctrd.Task(ctx, nil)
		if err != nil {
			if !errdefs.IsNotFound(err) {
				log.L.WithError(err).Errorf("failed to get task for container %s", ctrd.ID())
			}
		} else {
			pid = task.Pid()
		}

		criCtr.ctrs = &ctrs
		criCtr.meta = &c.Metadata
		criCtr.spec = spec
		criCtr.pid = pid

		return criCtr

	case *containers.Container:
		ctrs := c
		meta := &cstore.Metadata{}
		if ext := ctrs.Extensions[a.cri.ContainerMetadataExtensionKey()]; ext != nil {
			err := typeurl.UnmarshalTo(ext, meta)
			if err != nil {
				log.L.WithError(err).Errorf("failed to get metadata for container %s", ctrs.ID)
			}
		}

		criCtr.ctrs = ctrs
		criCtr.meta = meta

		return criCtr
	}

	log.L.Errorf("can't wrap %T as NRI container", ctr)
	criCtr.meta = &cstore.Metadata{}
	criCtr.spec = &runtimespec.Spec{}

	return criCtr
}

func (c *criContainer) GetDomain() string {
	return nriDomain
}

func (c *criContainer) GetID() string {
	if c.ctrs != nil {
		return c.ctrs.ID
	}
	return ""
}

func (c *criContainer) GetPodSandboxID() string {
	return c.spec.Annotations[annotations.SandboxID]
}

func (c *criContainer) GetName() string {
	return c.spec.Annotations[annotations.ContainerName]
}

func (c *criContainer) GetStatus() *nri.ContainerStatus {
	const (
		// completedExitReason is the exit reason when container exits with 0.
		completedExitReason = "Completed"
		// errorExitReason is the exit reason when container exits with non-zero.
		errorExitReason = "Error"
	)

	status := &nri.ContainerStatus{
		State: api.ContainerState_CONTAINER_UNKNOWN,
	}

	criCtr, err := c.api.cri.ContainerStore().Get(c.GetID())
	if err == nil {
		s := criCtr.Status.Get()
		switch s.State() {
		case cri.ContainerState_CONTAINER_CREATED:
			status.State = api.ContainerState_CONTAINER_CREATED
		case cri.ContainerState_CONTAINER_RUNNING:
			status.State = api.ContainerState_CONTAINER_RUNNING
		case cri.ContainerState_CONTAINER_EXITED:
			if s.ExitCode == 0 {
				status.Reason = completedExitReason
			} else {
				status.Reason = errorExitReason
			}
		}

		if status.Reason == "" {
			status.Reason = s.Reason
		}
		status.Message = s.Message
		status.Pid = s.Pid
		status.CreatedAt = s.CreatedAt
		status.StartedAt = s.StartedAt
		status.FinishedAt = s.FinishedAt
		status.ExitCode = s.ExitCode

		if status.Pid == 0 { // in StartContainer we don't have the PID in status yet
			status.Pid = c.pid
		}
	}

	if c.exit != nil { // when handling an exit event use the exit info
		status.State = api.ContainerState_CONTAINER_STOPPED
		status.FinishedAt = protobuf.FromTimestamp(c.exit.ExitedAt).UnixNano()
		status.ExitCode = int32(c.exit.ExitStatus)
	}

	return status
}

func (c *criContainer) GetLabels() map[string]string {
	if c.ctrs == nil {
		return nil
	}

	labels := maps.Clone(c.ctrs.Labels)
	if labels == nil {
		labels = map[string]string{}
	}

	if c.meta != nil && c.meta.Config != nil {
		maps.Copy(labels, c.meta.Config.Labels)
	}

	return labels
}

func (c *criContainer) GetAnnotations() map[string]string {
	annotations := maps.Clone(c.spec.Annotations)
	if annotations == nil {
		annotations = map[string]string{}
	}
	if c.meta != nil && c.meta.Config != nil {
		maps.Copy(annotations, c.meta.Config.Annotations)
	}

	return annotations
}

func (c *criContainer) GetArgs() []string {
	if c.spec.Process == nil {
		return nil
	}
	return api.DupStringSlice(c.spec.Process.Args)
}

func (c *criContainer) GetEnv() []string {
	if c.spec.Process == nil {
		return nil
	}
	return api.DupStringSlice(c.spec.Process.Env)
}

func (c *criContainer) GetMounts() []*api.Mount {
	return api.FromOCIMounts(c.spec.Mounts)
}

func (c *criContainer) GetHooks() *api.Hooks {
	return api.FromOCIHooks(c.spec.Hooks)
}

func (c *criContainer) GetLinuxContainer() nri.LinuxContainer {
	return c
}

func (c *criContainer) GetLinuxNamespaces() []*api.LinuxNamespace {
	if c.spec.Linux == nil {
		return nil
	}
	return api.FromOCILinuxNamespaces(c.spec.Linux.Namespaces)
}

func (c *criContainer) GetLinuxDevices() []*api.LinuxDevice {
	if c.spec.Linux == nil {
		return nil
	}
	return api.FromOCILinuxDevices(c.spec.Linux.Devices)
}

func (c *criContainer) GetLinuxResources() *api.LinuxResources {
	if c.spec.Linux == nil {
		return nil
	}
	return api.FromOCILinuxResources(c.spec.Linux.Resources, c.spec.Annotations)
}

func (c *criContainer) GetOOMScoreAdj() *int {
	if c.spec.Process == nil {
		return nil
	}
	return c.spec.Process.OOMScoreAdj
}

func (c *criContainer) GetCgroupsPath() string {
	if c.spec.Linux == nil {
		return ""
	}
	return c.spec.Linux.CgroupsPath
}

func (c *criContainer) GetIOPriority() *api.LinuxIOPriority {
	if c.spec.Process == nil {
		return nil
	}
	return api.FromOCILinuxIOPriority(c.spec.Process.IOPriority)
}

func (c *criContainer) GetScheduler() *api.LinuxScheduler {
	if c.spec.Process == nil || c.spec.Process.Scheduler == nil {
		return nil
	}
	return api.FromOCILinuxScheduler(c.spec.Process.Scheduler)
}

func (c *criContainer) GetNetDevices() map[string]*api.LinuxNetDevice {
	if c.spec.Linux == nil {
		return nil
	}
	return api.FromOCILinuxNetDevices(c.spec.Linux.NetDevices)
}

func (c *criContainer) GetCDIDevices() []*api.CDIDevice {
	if c.meta != nil && c.meta.Config != nil {
		devices := make([]*api.CDIDevice, 0, len(c.meta.Config.CDIDevices))
		for _, d := range c.meta.Config.CDIDevices {
			devices = append(devices, &api.CDIDevice{
				Name: d.Name,
			})
		}
		return devices
	}
	return nil
}

func (c *criContainer) GetImage() *api.Image {
	if c.meta == nil {
		return nil
	}
	if c.meta.ImageName == "" && c.meta.ImageDigest == "" && c.meta.ImageRef == "" {
		return nil
	}
	return &api.Image{
		// normalized image reference
		Name: c.meta.ImageName,
		// index/manifest digest
		Digest: c.meta.ImageDigest,
		// image config digest
		ConfigDigest: c.meta.ImageRef,
	}
}

func (c *criContainer) GetRdt() *api.LinuxRdt {
	if c.spec.Linux == nil || c.spec.Linux.IntelRdt == nil {
		return nil
	}
	return &api.LinuxRdt{
		ClosId:           api.String(c.spec.Linux.IntelRdt.ClosID),
		Schemata:         api.RepeatedString(c.spec.Linux.IntelRdt.Schemata),
		EnableMonitoring: api.Bool(c.spec.Linux.IntelRdt.EnableMonitoring),
	}
}

func (c *criContainer) GetSeccompProfile() *api.SecurityProfile {
	if c == nil || c.meta == nil || c.meta.Config == nil {
		return nil
	}

	profile := c.meta.Config.GetLinux().GetSecurityContext().GetSeccomp()
	if profile == nil {
		return nil
	}

	return &api.SecurityProfile{
		ProfileType:  api.SecurityProfile_ProfileType(profile.GetProfileType()),
		LocalhostRef: profile.GetLocalhostRef(),
	}
}

func (c *criContainer) GetSysctl() map[string]string {
	if c.spec.Linux == nil || len(c.spec.Linux.Sysctl) == 0 {
		return nil
	}
	return maps.Clone(c.spec.Linux.Sysctl)
}

func (c *criContainer) GetSeccompPolicy() *api.LinuxSeccomp {
	if c.spec.Linux == nil || c.spec.Linux.Seccomp == nil {
		return nil
	}

	return api.FromOCILinuxSeccomp(c.spec.Linux.Seccomp)
}

func (c *criContainer) GetPid() uint32 {
	return c.pid
}

func (c *criContainer) GetRlimits() []*api.POSIXRlimit {
	if c.spec == nil {
		return nil
	}

	var rlimits []*api.POSIXRlimit

	for _, l := range c.spec.Process.Rlimits {
		rlimits = append(rlimits, &api.POSIXRlimit{
			Type: l.Type,
			Hard: l.Hard,
			Soft: l.Soft,
		})
	}

	return rlimits
}

func (c *criContainer) GetUser() *api.User {
	if c.spec.Process == nil {
		return nil
	}

	return &api.User{
		Uid:            c.spec.Process.User.UID,
		Gid:            c.spec.Process.User.GID,
		AdditionalGids: slices.Clone(c.spec.Process.User.AdditionalGids),
	}
}

//
// conversion to/from CRI types
//

// fromCRILinuxResources converts linux container resources from CRI to NRI representation.
func fromCRILinuxResources(c *cri.LinuxContainerResources) *api.LinuxResources {
	if c == nil {
		return nil
	}
	shares, quota, period := uint64(c.CpuShares), c.CpuQuota, uint64(c.CpuPeriod)
	r := &api.LinuxResources{
		Cpu: &api.LinuxCPU{
			Shares: api.UInt64(&shares),
			Quota:  api.Int64(&quota),
			Period: api.UInt64(&period),
			Cpus:   c.CpusetCpus,
			Mems:   c.CpusetMems,
		},
		Memory: &api.LinuxMemory{
			Limit: api.Int64(&c.MemoryLimitInBytes),
		},
	}
	for _, l := range c.HugepageLimits {
		r.HugepageLimits = append(r.HugepageLimits,
			&api.HugepageLimit{
				PageSize: l.PageSize,
				Limit:    l.Limit,
			})
	}
	if len(c.Unified) != 0 {
		r.Unified = maps.Clone(c.Unified)
	}
	return r
}

// toCRIResources converts linux container resources from NRI to CRI representation.
func toCRIResources(r *api.LinuxResources, oomScoreAdj int64) *cri.LinuxContainerResources {
	if r == nil {
		return nil
	}
	o := &cri.LinuxContainerResources{}
	if r.Memory != nil {
		o.MemoryLimitInBytes = r.Memory.GetLimit().GetValue()
		o.OomScoreAdj = oomScoreAdj
	}
	if r.Cpu != nil {
		o.CpuShares = int64(r.Cpu.GetShares().GetValue())
		o.CpuPeriod = int64(r.Cpu.GetPeriod().GetValue())
		o.CpuQuota = r.Cpu.GetQuota().GetValue()
		o.CpusetCpus = r.Cpu.Cpus
		o.CpusetMems = r.Cpu.Mems
	}
	for _, l := range r.HugepageLimits {
		o.HugepageLimits = append(o.HugepageLimits, &cri.HugepageLimit{
			PageSize: l.PageSize,
			Limit:    l.Limit,
		})
	}
	if len(r.Unified) != 0 {
		o.Unified = maps.Clone(r.Unified)
	}

	return o
}
