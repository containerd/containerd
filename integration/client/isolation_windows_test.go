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
	"context"
	"os"
	"testing"
	"time"

	wstats "github.com/Microsoft/hcsshim/cmd/containerd-shim-runhcs-v1/stats"
	. "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/pkg/oci"
	"github.com/containerd/typeurl/v2"
	"github.com/stretchr/testify/require"
)

func TestWindowsContainerIsolation(t *testing.T) {
	if testing.Short() {
		t.Skip("requires the Windows containerd integration daemon")
	}

	for _, tc := range []struct {
		name   string
		hyperV bool
	}{
		{name: "process"},
		{name: "hyperv", hyperV: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Hyper-V needs an enabled hypervisor and, on a VM, nested virtualization.
			// Once opted in, runtime errors must fail the test.
			if tc.hyperV && os.Getenv("USE_HYPERV") != "1" {
				t.Skip("set USE_HYPERV=1 on a Hyper-V-capable test host")
			}

			c, err := newClient(t, address)
			require.NoError(t, err)
			defer c.Close()

			base, cancelBase := testContext(t)
			defer cancelBase()
			ctx, cancel := context.WithTimeout(base, 2*time.Minute)
			defer cancel()

			image, err := c.GetImage(ctx, testImage)
			require.NoError(t, err)

			id := "windows-isolation-" + tc.name
			specOpts := []oci.SpecOpts{oci.WithImageConfig(image), longCommand}
			if tc.hyperV {
				specOpts = append(specOpts, oci.WithWindowsHyperV)
			}
			container, err := c.NewContainer(ctx, id, WithNewSnapshot(id, image), WithNewSpec(specOpts...))
			require.NoError(t, err)
			defer func() {
				cleanup, cancel := context.WithTimeout(base, 30*time.Second)
				defer cancel()
				if err := container.Delete(cleanup, WithSnapshotCleanup); err != nil {
					t.Errorf("delete container: %v", err)
				}
			}()

			task, err := container.NewTask(ctx, empty())
			require.NoError(t, err)
			defer func() {
				cleanup, cancel := context.WithTimeout(base, 30*time.Second)
				defer cancel()
				if _, err := task.Delete(cleanup, WithProcessKill); err != nil {
					t.Errorf("delete task: %v", err)
				}
			}()

			require.NoError(t, task.Start(ctx))

			metric, err := task.Metrics(ctx)
			require.NoError(t, err)
			require.NotNil(t, metric)
			require.NotNil(t, metric.Data)
			var stats wstats.Statistics
			require.NoError(t, typeurl.UnmarshalTo(metric.Data, &stats))
			require.NotNil(t, stats.GetWindows(), "expected Windows container statistics")
			if tc.hyperV {
				require.NotNil(t, stats.GetVM(), "Hyper-V isolation should have utility VM statistics")
			} else {
				require.Nil(t, stats.GetVM(), "process isolation should not have utility VM statistics")
			}
		})
	}
}
