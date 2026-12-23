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
	"math"
	"testing"
	"time"

	cg2 "github.com/containerd/cgroups/v3/cgroup2/stats"
	"github.com/containerd/typeurl/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/containerd/containerd/api/services/tasks/v1"
	"github.com/containerd/containerd/api/types"
	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/sandbox"
	sandboxstore "github.com/containerd/containerd/v2/internal/cri/store/sandbox"
)

type sandboxMetricsService struct {
	fakeSandboxService
	controller sandbox.Controller
}

func (s *sandboxMetricsService) SandboxController(string) (sandbox.Controller, error) {
	return s.controller, nil
}

type sandboxMetricsController struct {
	fakeSandboxController
	metric *types.Metric
}

func (c *sandboxMetricsController) Metrics(context.Context, string) (*types.Metric, error) {
	return c.metric, nil
}

type emptyTaskMetrics struct{ tasks.TasksClient }

func (emptyTaskMetrics) Metrics(context.Context, *tasks.MetricsRequest, ...grpc.CallOption) (*tasks.MetricsResponse, error) {
	return &tasks.MetricsResponse{}, nil
}

func TestPodSandboxStatsTimestamps(t *testing.T) {
	client, err := containerd.New("", containerd.WithServices(containerd.WithTaskClient(emptyTaskMetrics{})))
	require.NoError(t, err)
	data, err := typeurl.MarshalAnyToProto(&cg2.Metrics{CPU: &cg2.CPUStat{}, Memory: &cg2.MemoryStat{}})
	require.NoError(t, err)

	for _, tc := range []struct {
		name string
		ts   *timestamppb.Timestamp
		want int64 // zero means local collection time
	}{
		{"first nanosecond", &timestamppb.Timestamp{Nanos: 1}, 1},
		{"last nanosecond", timestamppb.New(time.Unix(0, math.MaxInt64)), math.MaxInt64},
		{"missing", nil, 0},
		{"epoch", &timestamppb.Timestamp{}, 0},
		{"before epoch", &timestamppb.Timestamp{Seconds: -1}, 0},
		{"invalid nanos", &timestamppb.Timestamp{Nanos: 1e9}, 0},
		{"overflow", timestamppb.New(time.Unix(0, math.MaxInt64).Add(time.Nanosecond)), 0},
		{"overflow to positive", timestamppb.New(time.Date(2600, 1, 1, 0, 0, 0, 0, time.UTC)), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestCRIService()
			c.client = client
			sb := sandboxstore.NewSandbox(sandboxstore.Metadata{ID: "sandbox"}, sandboxstore.Status{State: sandboxstore.StateReady})
			require.NoError(t, c.sandboxStore.Add(sb))
			metric := &types.Metric{ID: sb.ID, Timestamp: tc.ts, Data: data}
			c.sandboxService = &sandboxMetricsService{controller: &sandboxMetricsController{metric: metric}}

			before := time.Now().UnixNano()
			stats, err := c.podSandboxStats(t.Context(), sb)
			after := time.Now().UnixNano()
			require.NoError(t, err)
			assert.GreaterOrEqual(t, stats.Linux.Process.Timestamp, before)
			assert.LessOrEqual(t, stats.Linux.Process.Timestamp, after)
			want := tc.want
			if want == 0 {
				want = stats.Linux.Process.Timestamp
			}
			assert.Equal(t, want, stats.Linux.Cpu.Timestamp)
			assert.Equal(t, want, stats.Linux.Memory.Timestamp)

			if tc.want == 1 {
				// Without background samples, one CPU second over one second of
				// controller time should yield one core, even on back-to-back calls.
				metric.Timestamp = timestamppb.New(tc.ts.AsTime().Add(time.Second))
				metric.Data, err = typeurl.MarshalAnyToProto(&cg2.Metrics{CPU: &cg2.CPUStat{UsageUsec: 1_000_000}})
				require.NoError(t, err)
				stats, err = c.podSandboxStats(t.Context(), sb)
				require.NoError(t, err)
				assert.Equal(t, uint64(1_000_000_000), stats.Linux.Cpu.GetUsageNanoCores().GetValue())
			}
		})
	}
}
