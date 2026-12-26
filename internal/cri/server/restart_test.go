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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/containerd/errdefs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"

	apitypes "github.com/containerd/containerd/api/types"
	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/sandbox"
	criconfig "github.com/containerd/containerd/v2/internal/cri/config"
	sandboxstore "github.com/containerd/containerd/v2/internal/cri/store/sandbox"
)

// statusSandboxService answers SandboxStatus per sandbox id and records the
// sandboxer each query was addressed to.
type statusSandboxService struct {
	fakeSandboxService
	mu         sync.Mutex
	status     func(context.Context, string) (sandbox.ControllerStatus, error)
	statuses   map[string]sandbox.ControllerStatus
	errs       map[string]error
	sandboxers map[string]string
}

func (s *statusSandboxService) SandboxStatus(ctx context.Context, sandboxer, id string, _ bool) (sandbox.ControllerStatus, error) {
	if s.status != nil {
		return s.status(ctx, id)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sandboxers[id] = sandboxer
	if err, ok := s.errs[id]; ok {
		return sandbox.ControllerStatus{}, err
	}
	return s.statuses[id], nil
}

// deletingSandboxStore records the ids of the deleted sandbox records.
type deletingSandboxStore struct {
	sandbox.Store
	deleted []string
}

func (s *deletingSandboxStore) Delete(_ context.Context, id string) error {
	s.deleted = append(s.deleted, id)
	return nil
}

func sandboxRecord(t *testing.T, id, sandboxer string, hostNetwork bool) sandbox.Sandbox {
	t.Helper()
	network := runtime.NamespaceMode_POD
	if hostNetwork {
		network = runtime.NamespaceMode_NODE
	}
	record := sandbox.Sandbox{
		ID:        id,
		Sandboxer: sandboxer,
		CreatedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
	}
	require.NoError(t, record.AddExtension(sandboxstore.MetadataKey, &sandboxstore.Metadata{
		ID:        id,
		Name:      "name-" + id,
		NetNSPath: "/var/run/netns/" + id,
		Config: &runtime.PodSandboxConfig{
			Metadata: &runtime.PodSandboxMetadata{Name: id, Namespace: "default", Uid: "uid-" + id},
			Linux: &runtime.LinuxPodSandboxConfig{
				SecurityContext: &runtime.LinuxSandboxSecurityContext{
					NamespaceOptions: &runtime.NamespaceOption{Network: network},
				},
			},
			// Host networking is expressed per platform: the namespace mode on
			// Linux, a host process pod on Windows.
			Windows: &runtime.WindowsPodSandboxConfig{
				SecurityContext: &runtime.WindowsSandboxSecurityContext{HostProcess: hostNetwork},
			},
		},
	}))
	return record
}

func TestRecoverSandboxesParallel(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	records := make([]sandbox.Sandbox, sandboxRecoveryConcurrency+1)
	// Zero-padded so that no id is a prefix of another in the store index.
	for i := range records {
		records[i] = sandboxRecord(t, fmt.Sprintf("sandbox-%02d", i), "shim", true)
	}
	started := make(chan struct{}, len(records))
	release := make(chan struct{})
	var mu sync.Mutex
	var active, peak int
	c := newTestCRIService()
	c.sandboxService = &statusSandboxService{
		status: func(ctx context.Context, id string) (sandbox.ControllerStatus, error) {
			mu.Lock()
			active++
			peak = max(peak, active)
			mu.Unlock()
			defer func() {
				mu.Lock()
				active--
				mu.Unlock()
			}()
			started <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
				return sandbox.ControllerStatus{}, ctx.Err()
			}
			if id == records[0].ID {
				return sandbox.ControllerStatus{}, context.DeadlineExceeded
			}
			return sandbox.ControllerStatus{State: runtime.PodSandboxState_SANDBOX_READY.String()}, nil
		},
	}
	done := make(chan struct{})
	go func() {
		c.recoverSandboxes(ctx, records)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	// Fill every worker with a blocked query.
	for range sandboxRecoveryConcurrency {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("sandbox status queries did not run concurrently")
		}
	}
	// Free one worker and ensure the queued record is also queried.
	select {
	case release <- struct{}{}:
	case <-ctx.Done():
		t.Fatal("no status query waiting for release")
	}
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("queued sandbox was not queried")
	}
	close(release)
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("sandbox recovery did not finish")
	}
	assert.Equal(t, sandboxRecoveryConcurrency, peak)
	for i, record := range records {
		sb, err := c.sandboxStore.Get(record.ID)
		require.NoError(t, err)
		want := sandboxstore.StateReady
		if i == 0 {
			want = sandboxstore.StateUnknown
		}
		assert.Equal(t, want, sb.Status.Get().State)
		assert.Error(t, c.sandboxNameIndex.Reserve(sb.Name, "another-id"))
	}
}

func TestRecoveredSandboxCreatedAt(t *testing.T) {
	c := newTestCRIService()
	c.sandboxService = &statusSandboxService{
		sandboxers: map[string]string{},
		statuses:   map[string]sandbox.ControllerStatus{"ready": {State: "SANDBOX_READY"}},
		errs:       map[string]error{"gone": errdefs.ErrNotFound},
	}
	records := []sandbox.Sandbox{
		sandboxRecord(t, "ready", "shim", true),
		sandboxRecord(t, "gone", "shim", true),
	}
	c.recoverSandboxes(t.Context(), records)
	for _, r := range records {
		resp, err := c.PodSandboxStatus(t.Context(), &runtime.PodSandboxStatusRequest{PodSandboxId: r.ID})
		require.NoError(t, err)
		assert.Equal(t, r.CreatedAt.UnixNano(), resp.Status.CreatedAt, r.ID)
	}

	// The stored creation time is used when the controller has no instance.
	createdAt := records[1].CreatedAt.Add(time.Second)
	sb := c.loadSandbox(t.Context(), records[1], sandboxstore.Metadata{ID: "gone", CreatedAt: createdAt})
	assert.Equal(t, createdAt, sb.Status.Get().CreatedAt)
}

func TestRecoverSandboxes(t *testing.T) {
	c := newTestCRIService()
	createdAt := time.Date(2026, 5, 6, 7, 8, 9, 0, time.UTC)
	exitedAt := createdAt.Add(time.Hour)

	svc := &statusSandboxService{
		statuses: map[string]sandbox.ControllerStatus{
			"ready": {
				SandboxID: "ready",
				Pid:       4242,
				State:     runtime.PodSandboxState_SANDBOX_READY.String(),
				CreatedAt: createdAt,
				Address:   "/run/shim/ready.sock",
				Version:   3,
			},
			"stopped": {
				SandboxID: "stopped",
				Pid:       0,
				State:     runtime.PodSandboxState_SANDBOX_NOTREADY.String(),
				CreatedAt: createdAt,
				ExitedAt:  exitedAt,
			},
			"odd-state": {
				SandboxID: "odd-state",
				State:     "SANDBOX_UNKNOWN",
			},
		},
		errs: map[string]error{
			"gone":   errdefs.ErrNotFound,
			"broken": errors.New("controller is unhappy"),
		},
		sandboxers: map[string]string{},
	}
	c.sandboxService = svc
	records := []sandbox.Sandbox{
		sandboxRecord(t, "ready", "shim", false),
		sandboxRecord(t, "stopped", "podsandbox", true),
		sandboxRecord(t, "odd-state", "shim", true),
		sandboxRecord(t, "gone", "shim", true),
		sandboxRecord(t, "broken", "remote", true),
	}
	c.recoverSandboxes(t.Context(), records)
	for _, r := range records {
		assert.Equal(t, r.Sandboxer, svc.sandboxers[r.ID])
		assert.Error(t, c.sandboxNameIndex.Reserve("name-"+r.ID, "another-id"))
	}

	// A ready sandbox keeps what the controller reported.
	ready, err := c.sandboxStore.Get("ready")
	require.NoError(t, err)
	status := ready.Status.Get()
	assert.Equal(t, sandboxstore.StateReady, status.State)
	assert.EqualValues(t, 4242, status.Pid)
	assert.Equal(t, createdAt, status.CreatedAt)
	assert.Equal(t, sandboxstore.Endpoint{Address: "/run/shim/ready.sock", Version: 3}, ready.Endpoint)
	assert.Equal(t, "shim", ready.Sandboxer)
	assert.Equal(t, "name-ready", ready.Name)

	// A stopped sandbox keeps its exit time.
	stopped, err := c.sandboxStore.Get("stopped")
	require.NoError(t, err)
	status = stopped.Status.Get()
	assert.Equal(t, sandboxstore.StateNotReady, status.State)
	assert.Zero(t, status.Pid)
	assert.Equal(t, exitedAt, status.ExitedAt)

	// A sandbox that is not on the host network gets its network namespace
	// handle back. hostNetwork decides per platform which sandboxes are on the
	// host network.
	for _, sb := range []sandboxstore.Sandbox{ready, stopped} {
		if hostNetwork(sb.Config) {
			assert.Nil(t, sb.NetNS, "no network namespace handle for the host network sandbox %s", sb.ID)
		} else {
			assert.NotNil(t, sb.NetNS, "sandbox %s should get its network namespace handle back", sb.ID)
		}
	}

	// A state the server does not know stays unknown.
	odd, err := c.sandboxStore.Get("odd-state")
	require.NoError(t, err)
	assert.Equal(t, sandboxstore.StateUnknown, odd.Status.Get().State)

	// A controller that does not have an instance for the sandbox reports it
	// not ready.
	gone, err := c.sandboxStore.Get("gone")
	require.NoError(t, err)
	assert.Equal(t, sandboxstore.StateNotReady, gone.Status.Get().State)

	// A controller that cannot answer leaves the state unknown, with the
	// record's creation time.
	broken, err := c.sandboxStore.Get("broken")
	require.NoError(t, err)
	assert.Equal(t, sandboxstore.StateUnknown, broken.Status.Get().State)
	assert.Equal(t, records[4].CreatedAt, broken.Status.Get().CreatedAt)
}

func TestRecoverSandboxMetadata(t *testing.T) {
	c := newTestCRIService()
	svc := &statusSandboxService{sandboxers: map[string]string{}}
	c.sandboxService = svc
	// A record written by 2.3 and 2.4 carries the SELinux label of its sandbox
	// as a controller label.
	labeled := sandboxRecord(t, "labeled", "podsandbox", true)
	labeled.Labels = map[string]string{"selinux_label": "system_u:system_r:container_t:s0:c1,c2"}
	// A pod label named selinux_label replaces the controller label and must
	// not stop the sandbox from being recovered.
	podLabeled := sandboxRecord(t, "pod-labeled", "podsandbox", true)
	podLabeled.Labels = map[string]string{"selinux_label": "blue"}
	ready := sandboxRecord(t, "ready", "shim", false)
	ready.Attachments = &apitypes.SandboxAttachments{Mounts: []*apitypes.Mount{{Type: "bind", Source: "/hosts", Target: "/etc/hosts"}}}
	require.NoError(t, ready.AddExtension(sandboxstore.UpdatedResourcesKey, &sandboxstore.UpdatedResources{
		Resources: &runtime.LinuxContainerResources{MemoryLimitInBytes: 5},
		Overhead:  &runtime.LinuxContainerResources{MemoryLimitInBytes: 10},
	}))

	c.recoverSandboxes(t.Context(), []sandbox.Sandbox{ready, labeled, podLabeled})
	assert.Equal(t, map[string]string{"ready": "shim", "labeled": "podsandbox", "pod-labeled": "podsandbox"}, svc.sandboxers)
	sb, err := c.sandboxStore.Get(ready.ID)
	require.NoError(t, err)
	status := sb.Status.Get()
	require.NotNil(t, status.Resources)
	assert.EqualValues(t, 5, status.Resources.GetLinux().GetMemoryLimitInBytes())
	require.NotNil(t, status.Overhead)
	assert.EqualValues(t, 10, status.Overhead.GetLinux().GetMemoryLimitInBytes())
	assert.Same(t, ready.Attachments, sb.Attachments)

	labeledSb, err := c.sandboxStore.Get("labeled")
	require.NoError(t, err)
	assert.Equal(t, "system_u:system_r:container_t:s0:c1,c2", labeledSb.ProcessLabel)

	_, err = c.sandboxStore.Get("pod-labeled")
	require.NoError(t, err)
}

func TestRecoverSandboxesDuplicateName(t *testing.T) {
	c := newTestCRIService()
	svc := &statusSandboxService{sandboxers: map[string]string{}}
	c.sandboxService = svc
	// A second record with the name of "ready".
	sameName := sandboxRecord(t, "same-name", "shim", true)
	var sameNameMeta sandboxstore.Metadata
	require.NoError(t, sameName.GetExtension(sandboxstore.MetadataKey, &sameNameMeta))
	sameNameMeta.Name = "name-ready"
	require.NoError(t, sameName.AddExtension(sandboxstore.MetadataKey, &sameNameMeta))

	records := []sandbox.Sandbox{sandboxRecord(t, "ready", "shim", true), sameName}
	c.recoverSandboxes(t.Context(), records)
	for _, r := range records {
		assert.Equal(t, r.Sandboxer, svc.sandboxers[r.ID])
		sb, err := c.sandboxStore.Get(r.ID)
		require.NoError(t, err)
		assert.Equal(t, "name-ready", sb.Name)
	}
	assert.Error(t, c.sandboxNameIndex.Reserve("name-ready", "another-id"))
}

func TestRecoverSandboxesInvalidRecords(t *testing.T) {
	store := &deletingSandboxStore{}
	c := newTestCRIService(func(service *criService) {
		client, err := containerd.New("", containerd.WithServices(containerd.WithSandboxStore(store)))
		require.NoError(t, err)
		service.client = client
	})
	svc := &statusSandboxService{sandboxers: map[string]string{}}
	c.sandboxService = svc
	records := []sandbox.Sandbox{
		{ID: "no-metadata", Sandboxer: "shim"},
		sandboxRecord(t, "bad id", "shim", true),
		sandboxRecord(t, "valid", "shim", true),
	}
	live := c.recoverSandboxes(t.Context(), records)
	assert.Equal(t, map[string]string{"bad id": "shim", "valid": "shim"}, svc.sandboxers)
	_, err := c.sandboxStore.Get("valid")
	require.NoError(t, err)

	// A record the cache cannot index is skipped. The other records are
	// unaffected.
	_, err = c.sandboxStore.Get("bad id")
	assert.True(t, errdefs.IsNotFound(err))
	assert.NoError(t, c.sandboxNameIndex.Reserve("name-bad id", "another-id"), "the name of a skipped sandbox is not reserved")

	// Skipped records still protect their directories from orphan cleanup.
	_, err = c.sandboxStore.Get("no-metadata")
	assert.True(t, errdefs.IsNotFound(err))
	assert.Empty(t, store.deleted)
	assert.Len(t, live, len(records))
	for _, record := range records {
		assert.Contains(t, live, record.ID)
	}
}

func TestCreateContainerIOWithoutShim(t *testing.T) {
	c := newTestCRIService()
	c.config.Runtimes = map[string]criconfig.Runtime{
		"streaming": {IOType: criconfig.IOTypeStreaming},
	}
	for id, state := range map[string]sandboxstore.State{
		"stopped": sandboxstore.StateNotReady,
		"unknown": sandboxstore.StateUnknown,
	} {
		require.NoError(t, c.sandboxStore.Add(sandboxstore.NewSandbox(
			sandboxstore.Metadata{ID: id, RuntimeHandler: "streaming"},
			sandboxstore.Status{State: state},
		)))
	}

	containerIO, err := c.createContainerIO("c1", "stopped", &runtime.ContainerConfig{})
	require.NoError(t, err)
	assert.Nil(t, containerIO)

	_, err = c.createContainerIO("c2", "unknown", &runtime.ContainerConfig{})
	require.ErrorContains(t, err, "address can not be empty")
}

func TestCleanupOrphanedIDDirs(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	for _, dir := range []string{"live", "orphan"} {
		require.NoError(t, os.Mkdir(filepath.Join(base, dir), 0o755))
	}
	// A file is not an id directory and is left alone.
	require.NoError(t, os.WriteFile(filepath.Join(base, "stray"), nil, 0o644))

	require.NoError(t, cleanupOrphanedIDDirs(ctx, map[string]struct{}{"live": {}}, base))

	assert.DirExists(t, filepath.Join(base, "live"), "a directory with a live id is kept")
	assert.NoDirExists(t, filepath.Join(base, "orphan"), "a directory without a live id is removed")
	assert.FileExists(t, filepath.Join(base, "stray"))

	// A missing base directory is not an error.
	require.NoError(t, cleanupOrphanedIDDirs(ctx, nil, filepath.Join(base, "missing")))
}
