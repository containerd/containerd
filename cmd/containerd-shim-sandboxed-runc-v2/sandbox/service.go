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

package sandbox

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"time"

	cgroupsv2 "github.com/containerd/cgroups/v3/cgroup2"
	api "github.com/containerd/containerd/api/runtime/sandbox/v1"
	"github.com/containerd/containerd/api/types"
	"github.com/containerd/errdefs"
	"github.com/containerd/errdefs/pkg/errgrpc"
	gorunc "github.com/containerd/go-runc"
	"github.com/containerd/log"
	"github.com/containerd/platforms"
	"github.com/containerd/plugin"
	"github.com/containerd/plugin/registry"
	"github.com/containerd/ttrpc"
	"github.com/containerd/typeurl/v2"
	"github.com/moby/sys/userns"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"google.golang.org/protobuf/types/known/anypb"

	"github.com/containerd/containerd/v2/pkg/protobuf"
	"github.com/containerd/containerd/v2/pkg/shutdown"
	"github.com/containerd/containerd/v2/pkg/sys/reaper"
	"github.com/containerd/containerd/v2/plugins"
)

// BinaryName is the name of this shim, used in messages. It serves the
// io.containerd.runc.v2 runtime type; a runtime handler reaches it through
// runtime_path.
const BinaryName = "containerd-shim-sandboxed-runc-v2"

// The sandbox states that SandboxStatus reports. The CRI server reads them as
// the names of its pod sandbox states.
const (
	stateReady    = "SANDBOX_READY"
	stateNotReady = "SANDBOX_NOTREADY"
)

func init() {
	registry.Register(&plugin.Registration{
		Type: plugins.TTRPCPlugin,
		ID:   "sandbox",
		Requires: []plugin.Type{
			plugins.InternalPlugin,
		},
		InitFn: func(ic *plugin.InitContext) (any, error) {
			ss, err := ic.GetByID(plugins.InternalPlugin, "shutdown")
			if err != nil {
				return nil, err
			}
			return NewService(ss.(shutdown.Service)), nil
		},
	})
}

// Service implements the sandbox ttrpc service. containerd starts one shim per
// sandbox, so a Service hosts at most one.
type Service struct {
	shutdown shutdown.Service

	mu      sync.Mutex
	sandbox *instance
}

type instance struct {
	cfg       *Config
	bundle    string
	pins      Pins
	spec      *anypb.Any
	createdAt time.Time
	// init is PID 1 of the pod PID namespace, nil unless the pod shares it.
	init *initProcess

	started    bool
	stopped    bool
	exitStatus uint32
	exitedAt   time.Time
	// done is closed once the sandbox is stopped.
	done chan struct{}
	// released is set once the init container, the pins and the files are
	// gone; a stopped sandbox may still hold them if releasing failed.
	released bool
}

var _ api.TTRPCSandboxService = (*Service)(nil)

// NewService returns a sandbox service. sd ends the shim on ShutdownSandbox.
func NewService(sd shutdown.Service) *Service {
	// The shim reaps its children itself, so go-runc must wait for the runc
	// commands through the reaper. The task service sets the same value, but
	// the sandbox service does not depend on it being created first.
	gorunc.Monitor = reaper.Default
	return &Service{shutdown: sd}
}

// RegisterTTRPC implements shim.TTRPCService.
func (s *Service) RegisterTTRPC(server *ttrpc.Server) error {
	api.RegisterTTRPCSandboxService(server, s)
	return nil
}

// findSandbox returns the hosted sandbox if it is the one asked for. The
// caller holds s.mu.
func (s *Service) findSandbox(id string) (*instance, error) {
	if s.sandbox == nil || s.sandbox.cfg.ID != id {
		return nil, fmt.Errorf("sandbox %q: %w", id, errdefs.ErrNotFound)
	}
	return s.sandbox, nil
}

// CreateSandbox sets the pod up: namespaces, hostname, sysctls and shared
// files. Nothing is left behind on failure.
func (s *Service) CreateSandbox(ctx context.Context, r *api.CreateSandboxRequest) (_ *api.CreateSandboxResponse, retErr error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.sandbox != nil {
		return nil, errgrpc.ToGRPCf(errdefs.ErrAlreadyExists, "shim already hosts sandbox %q", s.sandbox.cfg.ID)
	}
	if userns.RunningInUserNS() {
		return nil, errgrpc.ToGRPCf(errdefs.ErrNotImplemented, "%s does not support rootless containerd", BinaryName)
	}
	bundle := r.GetBundlePath()
	if bundle == "" {
		return nil, errgrpc.ToGRPCf(errdefs.ErrInvalidArgument, "sandbox %q: no bundle path", r.GetSandboxID())
	}
	cfg, err := ConfigFromRequest(r)
	if err != nil {
		return nil, errgrpc.ToGRPC(err)
	}
	log.G(ctx).WithField("id", cfg.ID).Warnf("%s is experimental: the pod sandbox runs without a pause container", BinaryName)

	defer func() {
		if retErr != nil {
			if err := Cleanup(ctx, bundle); err != nil {
				log.G(ctx).WithError(err).WithField("id", cfg.ID).Warn("failed to clean up after a failed sandbox creation")
			}
		}
	}()

	// If anything below fails, the container process of a shared-PID pod is
	// stopped before the deferred Cleanup. The failure may be the
	// cancellation of ctx itself.
	pins, p, err := setupNamespaces(ctx, bundle, cfg)
	if err != nil {
		return nil, errgrpc.ToGRPCf(err, "failed to set up the pod namespaces")
	}
	if p != nil {
		defer func() {
			if retErr != nil {
				if _, err := p.stop(context.WithoutCancel(ctx)); err != nil {
					log.G(ctx).WithError(err).WithField("id", cfg.ID).Warnf("failed to stop %s after a failed sandbox creation", InitBinary)
				}
			}
		}()
	}
	// TODO: SELinux. The shim allocates no pod process label and CRI does not
	// allocate one for a Sandbox API shim yet, so on an enforcing host the
	// containers of the pod without explicit SELinux options get independent
	// MCS labels and relabel the shared files and /dev/shm in turn, and the
	// pod-level SELinux options are not applied. Waits for
	// https://github.com/containerd/containerd/pull/14108, which allocates the
	// pod label in the CRI layer; the shim then applies the labels it is
	// handed to the files it creates.
	mounts, err := setupFiles(bundle, cfg)
	if err != nil {
		return nil, errgrpc.ToGRPCf(err, "failed to set up the pod files")
	}
	spec, err := typeurl.MarshalAnyToProto(sandboxSpec(cfg, pins, mounts))
	if err != nil {
		return nil, errgrpc.ToGRPCf(err, "failed to marshal the sandbox spec")
	}

	inst := &instance{
		cfg:       cfg,
		bundle:    bundle,
		pins:      pins,
		spec:      spec,
		createdAt: time.Now(),
		init:      p,
		done:      make(chan struct{}),
	}
	s.sandbox = inst
	if p != nil {
		// The watcher outlives this request: it keeps the namespace and
		// log fields of the request without its cancellation.
		go s.watchInit(context.WithoutCancel(ctx), inst)
	}
	return &api.CreateSandboxResponse{}, nil
}

// watchInit ends the sandbox when its init exits on its own: the kernel
// kills every process in a PID namespace whose PID 1 is gone, so the pod is
// over, as it is when a pause container dies. StopSandbox, which kills the
// init itself, records the exit first and leaves nothing to do here.
func (s *Service) watchInit(ctx context.Context, inst *instance) {
	<-inst.init.exited
	s.mu.Lock()
	defer s.mu.Unlock()
	if inst.stopped {
		return
	}
	log.G(ctx).WithField("id", inst.cfg.ID).Warnf("%s exited with status %d, stopping the sandbox", InitBinary, inst.init.exit.Status)
	if err := s.stop(ctx, inst); err != nil {
		log.G(ctx).WithError(err).WithField("id", inst.cfg.ID).Error("failed to stop the sandbox after its init exited")
	}
}

// StartSandbox marks the sandbox running. There is no process to start
// unless the pod shares its PID namespace, in which case the program of its
// PID 1 is exec'd now. The pid reported is 0 either way: the sandbox is
// path-backed and the spec describes what it holds, that PID namespace
// included. Starting it again returns the same response.
func (s *Service) StartSandbox(ctx context.Context, r *api.StartSandboxRequest) (*api.StartSandboxResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	inst, err := s.findSandbox(r.GetSandboxID())
	if err != nil {
		return nil, errgrpc.ToGRPC(err)
	}
	if inst.stopped {
		return nil, errgrpc.ToGRPCf(errdefs.ErrFailedPrecondition, "sandbox %q is stopped", inst.cfg.ID)
	}
	if !inst.started && inst.init != nil {
		if err := inst.init.runtime.Start(ctx, inst.init.id); err != nil {
			return nil, errgrpc.ToGRPCf(err, "failed to start %s", InitBinary)
		}
	}
	inst.started = true
	return &api.StartSandboxResponse{
		Pid:       0,
		CreatedAt: protobuf.ToTimestamp(inst.createdAt),
		Spec:      inst.spec,
	}, nil
}

// Platform implements the sandbox service: the sandbox runs on the host.
func (s *Service) Platform(ctx context.Context, r *api.PlatformRequest) (*api.PlatformResponse, error) {
	return &api.PlatformResponse{
		Platform: types.OCIPlatformToProto([]ocispec.Platform{platforms.DefaultSpec()})[0],
	}, nil
}

// StopSandbox releases the pod namespaces and files, and kills the init of a
// shared-PID pod, which ends whatever is left in the pod PID namespace.
// Containers still running keep the other namespaces they joined until they
// exit; CRI stops them first. Stopping twice is fine.
func (s *Service) StopSandbox(ctx context.Context, r *api.StopSandboxRequest) (*api.StopSandboxResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	inst, err := s.findSandbox(r.GetSandboxID())
	if err != nil {
		return nil, errgrpc.ToGRPC(err)
	}
	if err := s.stop(ctx, inst); err != nil {
		return nil, errgrpc.ToGRPC(err)
	}
	return &api.StopSandboxResponse{}, nil
}

// stop marks the sandbox stopped and releases what it holds. The init of a
// shared-PID pod is killed first, and its exit becomes the exit of the
// sandbox. Once the init is gone the sandbox is stopped, and Status and Wait
// report it, even if the release then fails: the pod PID namespace died with
// its init. A release that failed is retried by the next stop. The caller
// holds s.mu.
func (s *Service) stop(ctx context.Context, inst *instance) error {
	if !inst.stopped {
		exitedAt := time.Now()
		if inst.init != nil {
			exit, err := inst.init.kill(ctx)
			if err != nil {
				return fmt.Errorf("failed to stop sandbox %q: %w", inst.cfg.ID, err)
			}
			inst.exitStatus, exitedAt = uint32(exit.Status), exit.Timestamp
		}
		inst.stopped, inst.exitedAt = true, exitedAt
		close(inst.done)
	}
	if inst.released {
		return nil
	}
	if inst.init != nil {
		if err := inst.init.delete(ctx); err != nil {
			return fmt.Errorf("failed to stop sandbox %q: %w", inst.cfg.ID, err)
		}
	}
	if err := Cleanup(ctx, inst.bundle); err != nil {
		return fmt.Errorf("failed to clean up sandbox %q: %w", inst.cfg.ID, err)
	}
	inst.released = true
	return nil
}

// WaitSandbox blocks until the sandbox is stopped. The exit status is that
// of the init of a shared-PID pod, 0 for a sandbox without a process.
func (s *Service) WaitSandbox(ctx context.Context, r *api.WaitSandboxRequest) (*api.WaitSandboxResponse, error) {
	s.mu.Lock()
	inst, err := s.findSandbox(r.GetSandboxID())
	s.mu.Unlock()
	if err != nil {
		return nil, errgrpc.ToGRPC(err)
	}
	select {
	case <-inst.done:
	case <-ctx.Done():
		return nil, errgrpc.ToGRPC(ctx.Err())
	}
	return &api.WaitSandboxResponse{
		ExitStatus: inst.exitStatus,
		ExitedAt:   protobuf.ToTimestamp(inst.exitedAt),
	}, nil
}

// SandboxStatus reports the lifecycle state: ready from StartSandbox until the
// sandbox is stopped, not ready before and after. The verbose info carries
// only shim specific keys; the CRI server builds its own verbose document.
func (s *Service) SandboxStatus(ctx context.Context, r *api.SandboxStatusRequest) (*api.SandboxStatusResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	inst, err := s.findSandbox(r.GetSandboxID())
	if err != nil {
		return nil, errgrpc.ToGRPC(err)
	}
	resp := &api.SandboxStatusResponse{
		SandboxID: inst.cfg.ID,
		Pid:       0,
		State:     stateNotReady,
		CreatedAt: protobuf.ToTimestamp(inst.createdAt),
	}
	switch {
	case inst.stopped:
		resp.ExitedAt = protobuf.ToTimestamp(inst.exitedAt)
	case inst.started:
		resp.State = stateReady
	}
	if r.GetVerbose() {
		var initPid string
		if inst.init != nil {
			initPid = strconv.Itoa(inst.init.pid)
		}
		resp.Info = make(map[string]string, 5)
		for _, kv := range [][2]string{
			{BinaryName + "/netns", inst.cfg.NetNSPath},
			{BinaryName + "/ipcns", inst.pins.IPC},
			{BinaryName + "/utsns", inst.pins.UTS},
			{BinaryName + "/hostname", inst.cfg.Hostname},
			{BinaryName + "/init-pid", initPid},
		} {
			if kv[1] != "" {
				resp.Info[kv[0]] = kv[1]
			}
		}
	}
	return resp, nil
}

// PingSandbox implements the sandbox service.
func (s *Service) PingSandbox(ctx context.Context, r *api.PingRequest) (*api.PingResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.findSandbox(r.GetSandboxID()); err != nil {
		return nil, errgrpc.ToGRPC(err)
	}
	return &api.PingResponse{}, nil
}

// ShutdownSandbox stops the sandbox if needed, forgets it and ends the shim.
// The containers of the pod are gone by then: CRI removes them before it
// removes the pod. Shutting down twice, or a shim that hosts no sandbox (its
// creation failed), is fine; a request for another sandbox than the hosted
// one is NotFound and leaves it running.
func (s *Service) ShutdownSandbox(ctx context.Context, r *api.ShutdownSandboxRequest) (*api.ShutdownSandboxResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sandbox != nil {
		inst, err := s.findSandbox(r.GetSandboxID())
		if err != nil {
			return nil, errgrpc.ToGRPC(err)
		}
		if err := s.stop(ctx, inst); err != nil {
			return nil, errgrpc.ToGRPC(err)
		}
		s.sandbox = nil
	}
	s.shutdown.Shutdown()
	return &api.ShutdownSandboxResponse{}, nil
}

// SandboxMetrics reports the cgroup v2 stats of the pod cgroup, encoded the
// way CRI expects sandbox metrics (a *cgroup2/stats.Metrics). The sandbox has
// no process of its own (the init of a shared-PID pod sits in the pod cgroup
// like any container), so the aggregate pod cgroup is the only meaningful
// source. CRI polls this every second; the cgroup files are read outside the
// lock.
func (s *Service) SandboxMetrics(ctx context.Context, r *api.SandboxMetricsRequest) (*api.SandboxMetricsResponse, error) {
	s.mu.Lock()
	inst, err := s.findSandbox(r.GetSandboxID())
	s.mu.Unlock()
	if err != nil {
		return nil, errgrpc.ToGRPC(err)
	}
	id, cgroupParent := inst.cfg.ID, inst.cfg.CgroupParent
	if cgroupParent == "" {
		return nil, errgrpc.ToGRPCf(errdefs.ErrNotFound, "sandbox %q has no cgroup parent", id)
	}
	cg, err := cgroupsv2.Load(cgroupParent)
	if err != nil {
		return nil, errgrpc.ToGRPCf(err, "failed to load sandbox cgroup %q", cgroupParent)
	}
	stats, err := cg.StatFiltered(cgroupsv2.StatCPU | cgroupsv2.StatMemory)
	if err != nil {
		return nil, errgrpc.ToGRPCf(err, "failed to read sandbox cgroup %q", cgroupParent)
	}
	data, err := typeurl.MarshalAnyToProto(stats)
	if err != nil {
		return nil, errgrpc.ToGRPCf(err, "failed to marshal sandbox metrics")
	}
	return &api.SandboxMetricsResponse{Metrics: &types.Metric{
		Timestamp: protobuf.ToTimestamp(time.Now()),
		ID:        id,
		Data:      data,
	}}, nil
}

// UpdateSandbox is not implemented: the sandbox has no resources of its own.
func (s *Service) UpdateSandbox(ctx context.Context, r *api.UpdateSandboxRequest) (*api.UpdateSandboxResponse, error) {
	return nil, errgrpc.ToGRPCf(errdefs.ErrNotImplemented, "%s does not implement UpdateSandbox", BinaryName)
}

// CheckpointSandbox is not implemented.
func (s *Service) CheckpointSandbox(ctx context.Context, r *api.CheckpointSandboxRequest) (*api.CheckpointSandboxResponse, error) {
	return nil, errgrpc.ToGRPCf(errdefs.ErrNotImplemented, "%s does not implement CheckpointSandbox", BinaryName)
}

// RestoreSandbox is not implemented.
func (s *Service) RestoreSandbox(ctx context.Context, r *api.RestoreSandboxRequest) (*api.RestoreSandboxResponse, error) {
	return nil, errgrpc.ToGRPCf(errdefs.ErrNotImplemented, "%s does not implement RestoreSandbox", BinaryName)
}
