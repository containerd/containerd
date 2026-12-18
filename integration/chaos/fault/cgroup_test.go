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

package fault

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/containerd/cgroups/v3"
	"github.com/containerd/cgroups/v3/cgroup2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/containerd/containerd/v2/pkg/testutil"
)

func TestFreezeWaitsForCompletion(t *testing.T) {
	group := newTestCgroup(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	restorer, err := Freeze("freeze", group).Inject(ctx)
	require.NoError(t, err)
	events := readCgroupFile(t, group, "cgroup.events")
	require.Contains(t, events, "populated 1\n")
	require.Contains(t, events, "frozen 1\n")

	require.NoError(t, restorer.Restore(t.Context()))
	require.Equal(t, "0\n", readCgroupFile(t, group, "cgroup.freeze"))
}

func TestFreezeTimeout(t *testing.T) {
	group := newTestCgroup(t)
	ctx, cancel := context.WithTimeout(t.Context(), 0)
	defer cancel()

	restorer, err := Freeze("freeze", group).Inject(ctx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Nil(t, restorer)
	require.Equal(t, "0\n", readCgroupFile(t, group, "cgroup.freeze"))
}

func readCgroupFile(t *testing.T, group, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(cgroupRoot, group, name))
	require.NoError(t, err)
	return string(data)
}

func newTestCgroup(t *testing.T) string {
	t.Helper()
	testutil.RequiresRoot(t)
	if cgroups.Mode() != cgroups.Unified {
		t.Skip("requires cgroup v2")
	}
	if _, err := exec.LookPath("sleep"); err != nil {
		t.Skip("requires sleep")
	}

	dir, err := os.MkdirTemp(cgroupRoot, "containerd-freeze-")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, os.Remove(dir)) })

	group := "/" + filepath.Base(dir)
	cg, err := cgroup2.Load(group)
	require.NoError(t, err)

	cmd := exec.CommandContext(t.Context(), "sleep", "60")
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Wait() })
	require.NoError(t, cg.AddProc(uint64(cmd.Process.Pid)))
	return group
}
