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

	cgroup2 "github.com/containerd/cgroups/v3/cgroup2"
)

const (
	throttled = cgroup2.CPUMax("5000 100000") // 5% of one CPU
	unlimited = cgroup2.CPUMax("max 100000")
)

type cgroupFault struct {
	name    string
	group   string
	inject  func(*cgroup2.Manager) error
	restore func(*cgroup2.Manager) error
}

func (f *cgroupFault) Name() string {
	return f.name
}

func (f *cgroupFault) Inject(context.Context) (Restorer, error) {
	cg, err := cgroup2.Load(f.group)
	if err != nil {
		return nil, err
	}
	if err := f.inject(cg); err != nil {
		return nil, errors.Join(err, f.restore(cg))
	}
	return restoreFunc(func(context.Context) error {
		return f.restore(cg)
	}), nil
}

func Freeze(name, group string) Fault {
	return &cgroupFault{
		name:    name,
		group:   group,
		inject:  func(cg *cgroup2.Manager) error { return cg.Freeze() },
		restore: func(cg *cgroup2.Manager) error { return cg.Thaw() },
	}
}

func Throttle(name, group string) Fault {
	return &cgroupFault{
		name:    name,
		group:   group,
		inject:  func(cg *cgroup2.Manager) error { return cg.Update(cpuMax(throttled)) },
		restore: func(cg *cgroup2.Manager) error { return cg.Update(cpuMax(unlimited)) },
	}
}

func cpuMax(limit cgroup2.CPUMax) *cgroup2.Resources {
	return &cgroup2.Resources{CPU: &cgroup2.CPU{Max: limit}}
}
