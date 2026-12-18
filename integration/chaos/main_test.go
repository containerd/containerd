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

package chaos

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	runtimeapi "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/containerd/containerd/v2/integration/chaos/fault"
	"github.com/containerd/containerd/v2/integration/chaos/node"
	"github.com/containerd/containerd/v2/integration/chaos/podworker"
	"github.com/containerd/containerd/v2/integration/chaos/record"
	"github.com/containerd/containerd/v2/integration/chaos/utils"
	"github.com/containerd/containerd/v2/pkg/testutil"
)

const (
	podWorkerN    = 10
	chaosDuration = 5 * time.Minute

	faultCooldown       = 30 * time.Second
	faultHoldMin        = 5 * time.Second
	faultHoldMax        = 20 * time.Second
	faultRestoreTimeout = 30 * time.Second

	observeIntervalMin = 500 * time.Millisecond
	observeIntervalMax = 2 * time.Second

	podErrorBackoff = 100 * time.Millisecond
	criTimeout      = 10 * time.Second
	leakTimeout     = 2 * time.Minute
)

var (
	podExecs = [][]string{
		{"true"},
		{"id"},
		{"sh", "-c", "seq 1 10000"},
	}

	podConfigs = []podworker.PodConfig{
		{Exec: podExecs},
		{Options: []podworker.Option{podworker.WithHostNetwork()}, Exec: podExecs},
		{Options: []podworker.Option{podworker.WithUserNamespace()}, Exec: podExecs},
		{Options: []podworker.Option{podworker.WithHostNetwork(), podworker.WithUserNamespace()}, Exec: podExecs},
	}
)

func TestChaos(t *testing.T) {
	testutil.RequiresRoot(t)

	r := newChaosRunner(t)
	r.run(chaosDuration)
	r.requireNoLeaks()
	r.requireHealthy()
}

type chaosRunner struct {
	t       *testing.T
	node    *node.Node
	rec     *record.Recorder
	sandbox *fault.Sandbox
	worker  *podworker.Worker

	totalPods     atomic.Int64
	completedPods atomic.Int64
	faultCounts   map[string]int
}

func newChaosRunner(t *testing.T) *chaosRunner {
	workdir := prepareWorkdir(t)
	rec := startRecorder(t, workdir)
	sandbox := fault.NewSandbox(filepath.Join(workdir, "cni-failpoints"))
	n := startNode(t, workdir, grpc.WithChainUnaryInterceptor(
		sandbox.UnaryClientInterceptor(),
		rec.UnaryClientInterceptor(),
	))
	return &chaosRunner{
		t:           t,
		node:        n,
		rec:         rec,
		sandbox:     sandbox,
		worker:      &podworker.Worker{CRI: n.CRI, CgroupParent: n.Cgroups.Pods},
		faultCounts: map[string]int{},
	}
}

func (r *chaosRunner) faults() []utils.Weighted[fault.Fault] {
	return []utils.Weighted[fault.Fault]{
		{Item: fault.Freeze("freeze-containerd", r.node.Cgroups.Daemon), Weight: 1},
		{Item: fault.Freeze("freeze-shims", r.node.Cgroups.Shims), Weight: 1},
		{Item: fault.Throttle("throttle-containerd", r.node.Cgroups.Daemon), Weight: 1},
		{Item: fault.Throttle("throttle-shims", r.node.Cgroups.Shims), Weight: 1},
		{Item: r.sandbox, Weight: 4},
	}
}

func (r *chaosRunner) run(d time.Duration) {
	r.t.Logf("starting chaos for %s with %d pod workers", d, podWorkerN)
	ctx, cancel := context.WithTimeout(r.t.Context(), d)
	defer cancel()

	var wg sync.WaitGroup
	wg.Go(func() { r.runFaults(ctx) })
	wg.Go(func() { r.runObserver(ctx) })
	for id := 1; id <= podWorkerN; id++ {
		wg.Go(func() { r.runPodWorker(ctx, id) })
	}
	wg.Wait()

	total, completed := r.totalPods.Load(), r.completedPods.Load()
	r.t.Logf("pods: total=%d completed=%d failed=%d, faults: %v", total, completed, total-completed, r.faultCounts)
	require.Positive(r.t, completed, "expected at least one pod to complete during chaos")
}

func (r *chaosRunner) runPodWorker(ctx context.Context, id int) {
	prefix := fmt.Sprintf("podworker-%02d", id)
	runCtx := record.WithTrack(r.t.Context(), prefix)
	for ctx.Err() == nil {
		r.totalPods.Add(1)
		if err := r.runPod(runCtx, prefix, utils.RandomPick(podConfigs)); err != nil {
			r.t.Log(err)
			sleep(ctx, podErrorBackoff)
			continue
		}
		r.completedPods.Add(1)
	}
}

func (r *chaosRunner) runPod(ctx context.Context, prefix string, cfg podworker.PodConfig) error {
	span := r.rec.Start(ctx, "pod", "pod-run")
	err := r.worker.Run(ctx, prefix, cfg)
	span.End(err)
	return err
}

func (r *chaosRunner) runObserver(ctx context.Context) {
	obsCtx := record.WithTrack(ctx, "observer")
	for sleep(ctx, utils.RandomDuration(observeIntervalMin, observeIntervalMax)) {
		if err := relistOnce(obsCtx, r.node.CRI); err != nil {
			r.t.Logf("observe: %v", err)
		}
	}
}

func (r *chaosRunner) runFaults(ctx context.Context) {
	faults := r.faults()
	faultCtx := record.WithTrack(ctx, "fault")
	for sleep(ctx, faultCooldown) {
		f := utils.RandomPickWeighted(faults)
		hold := utils.RandomDuration(faultHoldMin, faultHoldMax)
		r.faultCounts[f.Name()]++

		r.t.Logf("%s: start, hold %s", f.Name(), hold)
		span := r.rec.Start(faultCtx, "fault", f.Name())
		span.Set("hold", hold.String())
		restorer, err := f.Inject(faultCtx)
		if err == nil {
			sleep(faultCtx, hold)
			err = utils.WithTimeout(context.WithoutCancel(faultCtx), faultRestoreTimeout, restorer.Restore)
		}
		span.End(err)
		assert.NoError(r.t, err, f.Name())
		r.t.Logf("%s: end", f.Name())
	}
}

func (r *chaosRunner) requireNoLeaks() {
	purged, err := r.node.Purge(record.WithTrack(r.t.Context(), "purge"))
	require.NoError(r.t, err)
	r.t.Logf("purged %d sandboxes: %v", len(purged), purged)

	r.t.Logf("checking for resource leaks (timeout %s)", leakTimeout)
	leakCtx := record.WithTrack(r.t.Context(), "leak-check")
	require.EventuallyWithT(r.t, func(c *assert.CollectT) {
		leaks, err := r.node.Leaks(leakCtx)
		if assert.NoError(c, err) && len(leaks) > 0 {
			assert.Failf(c, "leaked resources", "\n%s", leaks)
		}
	}, leakTimeout, time.Second)
}

func (r *chaosRunner) requireHealthy() {
	r.t.Log("running post-chaos health probes")
	probeCtx := record.WithTrack(r.t.Context(), "probe")
	for _, cfg := range podConfigs {
		require.NoError(r.t, r.runPod(probeCtx, "probe", cfg), "node failed post-chaos health probe")
	}
}

func relistOnce(ctx context.Context, cri runtimeapi.RuntimeServiceClient) error {
	return utils.WithTimeout(ctx, criTimeout, func(ctx context.Context) error {
		if _, err := cri.ListPodSandbox(ctx, &runtimeapi.ListPodSandboxRequest{}); err != nil {
			return fmt.Errorf("ListPodSandbox: %w", err)
		}
		if _, err := cri.ListContainers(ctx, &runtimeapi.ListContainersRequest{}); err != nil {
			return fmt.Errorf("ListContainers: %w", err)
		}
		return nil
	})
}

func prepareWorkdir(t *testing.T) string {
	workdir := t.TempDir()
	require.NoError(t, os.Chmod(filepath.Dir(workdir), 0o755))
	require.NoError(t, os.Chmod(workdir, 0o755))
	return workdir
}

func startRecorder(t *testing.T, workdir string) *record.Recorder {
	eventsPath, tracePath := filepath.Join(workdir, "events.jsonl"), filepath.Join(workdir, "trace.json")
	rec, err := record.New(eventsPath)
	require.NoError(t, err)
	t.Cleanup(func() {
		assert.NoError(t, rec.Close())
		assert.NoError(t, record.ConvertTrace(eventsPath, tracePath))
		keepArtifacts(t, eventsPath, tracePath)
	})
	return rec
}

func startNode(t *testing.T, workdir string, dialOpts ...grpc.DialOption) *node.Node {
	n, err := node.New(node.Config{
		Dir:            workdir,
		ShimBinary:     fault.ShimBinary,
		CNIPlugin:      fault.CNIPlugin,
		PodAnnotations: []string{fault.ShimAnnotationPattern},
		DialOptions:    dialOpts,
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		assert.NoError(t, n.Close())
		keepArtifacts(t, n.LogPath())
	})
	require.NoError(t, n.Start(record.WithTrack(t.Context(), "setup")))
	return n
}

func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

func keepArtifacts(t *testing.T, paths ...string) {
	for _, p := range paths {
		if err := os.Rename(p, filepath.Join(t.ArtifactDir(), filepath.Base(p))); !errors.Is(err, fs.ErrNotExist) {
			assert.NoError(t, err)
		}
	}
}
