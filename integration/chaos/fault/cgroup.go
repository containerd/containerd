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
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	cgroup2 "github.com/containerd/cgroups/v3/cgroup2"
	"k8s.io/apimachinery/pkg/util/wait"
)

const (
	cgroupRoot = "/sys/fs/cgroup"
	throttled  = cgroup2.CPUMax("5000 100000") // 5% of one CPU
	unlimited  = cgroup2.CPUMax("max 100000")
)

type cgroupTarget struct {
	name  string
	group string
}

func (c cgroupTarget) Name() string {
	return c.name
}

type freezeFault struct{ cgroupTarget }

func Freeze(name, group string) Fault {
	return freezeFault{cgroupTarget{name: name, group: group}}
}

func (f freezeFault) Inject(ctx context.Context) (Restorer, error) {
	cg, err := cgroup2.Load(f.group)
	if err != nil {
		return nil, err
	}
	err = cg.Freeze()
	if err == nil {
		err = waitForFrozen(ctx, filepath.Join(cgroupRoot, f.group, "cgroup.events"))
	}
	if err != nil {
		return nil, errors.Join(err, cg.Thaw())
	}
	return restoreFunc(func(context.Context) error {
		return cg.Thaw()
	}), nil
}

func waitForFrozen(ctx context.Context, events string) error {
	return wait.PollUntilContextCancel(ctx, 10*time.Millisecond, false, func(context.Context) (bool, error) {
		data, err := os.ReadFile(events)
		return strings.Contains(string(data), "frozen 1"), err
	})
}

type throttleFault struct{ cgroupTarget }

func Throttle(name, group string) Fault {
	return throttleFault{cgroupTarget{name: name, group: group}}
}

func (f throttleFault) Inject(ctx context.Context) (Restorer, error) {
	cg, err := cgroup2.Load(f.group)
	if err != nil {
		return nil, err
	}
	restore := restoreFunc(func(context.Context) error {
		return cg.Update(cpuMax(unlimited))
	})
	if err := cg.Update(cpuMax(throttled)); err != nil {
		return nil, errors.Join(err, restore(ctx))
	}
	return restore, nil
}

func cpuMax(limit cgroup2.CPUMax) *cgroup2.Resources {
	return &cgroup2.Resources{CPU: &cgroup2.CPU{Max: limit}}
}
