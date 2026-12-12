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

package node

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"time"

	cgroup2 "github.com/containerd/cgroups/v3/cgroup2"

	"github.com/containerd/containerd/v2/integration/chaos/utils"
)

const (
	cgroupMount = "/sys/fs/cgroup"
	killPoll    = 100 * time.Millisecond
	killTimeout = 10 * time.Second
)

// Cgroups holds the cgroup v2 hierarchy for one test node:
//
//	/chaos-<id>/
//	├── daemon/              (containerd process)
//	├── shims/               (shim processes)
//	└── pods/                (CgroupParent passed to CRI)
//	    ├── <sandbox-id>/    (pause container, created by containerd/runtime)
//	    └── <container-id>/  (app container, created by containerd/runtime)
type Cgroups struct {
	Daemon string
	Shims  string
	Pods   string

	root string
}

func newCgroups(root string) Cgroups {
	return Cgroups{
		Daemon: filepath.Join(root, "daemon"),
		Shims:  filepath.Join(root, "shims"),
		Pods:   filepath.Join(root, "pods"),
		root:   root,
	}
}

func (c Cgroups) create() error {
	for _, group := range []string{c.Daemon, c.Shims, c.Pods} {
		if _, err := cgroup2.NewManager(cgroupMount, group, &cgroup2.Resources{CPU: &cgroup2.CPU{}}); err != nil {
			return err
		}
	}
	return nil
}

func (c Cgroups) remove() error {
	root, err := cgroup2.Load(c.root)
	if err != nil {
		return err
	}
	if err := root.Delete(); err == nil || errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err := root.Kill(); err != nil {
		return err
	}
	if err := utils.Retry(context.Background(), killPoll, killTimeout, func(context.Context) error {
		return root.Delete()
	}); err != nil {
		return fmt.Errorf("delete cgroup %s: %w", c.root, err)
	}
	return nil
}
