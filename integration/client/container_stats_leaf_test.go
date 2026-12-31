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

package client

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/containerd/cgroups/v3"
	cg1 "github.com/containerd/cgroups/v3/cgroup1/stats"
	cg2 "github.com/containerd/cgroups/v3/cgroup2/stats"
	"github.com/containerd/containerd/api/types/runc/options"
	"github.com/containerd/typeurl/v2"
	"github.com/stretchr/testify/require"

	. "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/pkg/oci"
	"github.com/containerd/containerd/v2/plugins"
)

// TestContainerStatsLeafCgroup verifies that Stats uses the container's cgroup
// root, not the init process's leaf cgroup. A runtime wrapper moves the init
// process into init.scope during create, which is the layout used by
// system-container runtimes.
func TestContainerStatsLeafCgroup(t *testing.T) {
	if cgroups.Mode() != cgroups.Unified {
		t.Skip("requires cgroup v2")
	}
	runcPath, err := exec.LookPath("runc")
	if err != nil {
		t.Skip("runc not found")
	}

	client, err := newClient(t, address)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	ctx, cancel := testContext(t)
	defer cancel()

	image, err := client.GetImage(ctx, testImage)
	if err != nil {
		t.Fatal(err)
	}

	const memoryLimit uint64 = 256 * 1024 * 1024
	wrapper := filepath.Join(t.TempDir(), "runc-leaf")
	script := fmt.Sprintf(`#!/bin/sh
set -eu
RUNC=%s
"$RUNC" "$@"
rc=$?
case " $* " in
*" create "*)
  pidfile=""; prev=""
  for arg in "$@"; do
    if [ "$prev" = "--pid-file" ]; then pidfile="$arg"; fi
    prev="$arg"
  done
  if [ -n "$pidfile" ] && [ -s "$pidfile" ]; then
    pid=$(cat "$pidfile")
    root=$(sed -n 's|^0::||p' "/proc/$pid/cgroup")
    mkdir -p "/sys/fs/cgroup${root}/init.scope"
    echo "$pid" > "/sys/fs/cgroup${root}/init.scope/cgroup.procs"
  fi
  ;;
esac
exit $rc
`, runcPath)
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	id := t.Name()
	container, err := client.NewContainer(ctx, id,
		WithNewSnapshot(id, image),
		WithNewSpec(oci.WithImageConfig(image), longCommand, oci.WithMemoryLimit(memoryLimit)),
		WithRuntime(plugins.RuntimeRuncV2, &options.Options{BinaryName: wrapper}),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer container.Delete(ctx, WithSnapshotCleanup)

	task, err := container.NewTask(ctx, empty())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = task.Delete(ctx, WithProcessKill)
	}()

	statusC, err := task.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = task.Kill(ctx, syscall.SIGKILL)
		<-statusC
	}()

	if err := task.Start(ctx); err != nil {
		t.Fatal(err)
	}

	metric, err := task.Metrics(ctx)
	if err != nil {
		t.Fatal(err)
	}
	data, err := typeurl.UnmarshalAny(metric.Data)
	if err != nil {
		t.Fatal(err)
	}
	switch stats := data.(type) {
	case *cg2.Metrics:
		require.NotNil(t, stats.Memory)
		require.Equal(t, memoryLimit, stats.Memory.UsageLimit)
	case *cg1.Metrics:
		require.NotNil(t, stats.Memory)
		require.Equal(t, memoryLimit, stats.Memory.Usage.Limit)
	default:
		t.Fatalf("unexpected metrics type %T", data)
	}
}
