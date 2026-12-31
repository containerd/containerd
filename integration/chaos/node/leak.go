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
	"net/netip"
	"os"
	"path/filepath"
	"strings"

	cgroup2 "github.com/containerd/cgroups/v3/cgroup2"
	"github.com/moby/sys/mountinfo"
	runtimeapi "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/containerd/containerd/v2/integration/chaos/utils"
)

type Leak struct {
	Kind   string
	Target string
}

type Leaks []Leak

func (ls Leaks) String() string {
	if len(ls) == 0 {
		return "no leaks"
	}
	var kinds []string
	grouped := map[string][]string{}
	for _, l := range ls {
		if _, ok := grouped[l.Kind]; !ok {
			kinds = append(kinds, l.Kind)
		}
		grouped[l.Kind] = append(grouped[l.Kind], l.Target)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "found %d leaks:", len(ls))
	for _, kind := range kinds {
		targets := grouped[kind]
		fmt.Fprintf(&b, "\n  %s (%d):", kind, len(targets))
		for _, target := range targets {
			fmt.Fprintf(&b, "\n    - %s", target)
		}
	}
	return b.String()
}

func (n *Node) Leaks(ctx context.Context) (Leaks, error) {
	var leaks Leaks
	for _, find := range []func(context.Context) ([]Leak, error){
		n.leakedSandboxes,
		n.leakedContainers,
		n.leakedProcesses,
		n.leakedChildCgroups,
		n.leakedMounts,
		n.leakedPodIPs,
		n.leakedShimSockets,
	} {
		found, err := find(ctx)
		if err != nil {
			return nil, err
		}
		leaks = append(leaks, found...)
	}
	return leaks, nil
}

func (n *Node) leakedSandboxes(ctx context.Context) ([]Leak, error) {
	resp, err := utils.WithTimeoutResult(ctx, criCallTimeout, func(ctx context.Context) (*runtimeapi.ListPodSandboxResponse, error) {
		return n.CRI.ListPodSandbox(ctx, &runtimeapi.ListPodSandboxRequest{})
	})
	if err != nil {
		return nil, err
	}
	var leaks []Leak
	for _, sb := range resp.GetItems() {
		leaks = append(leaks, Leak{Kind: "cri sandbox", Target: sb.GetId()})
	}
	return leaks, nil
}

func (n *Node) leakedContainers(ctx context.Context) ([]Leak, error) {
	resp, err := utils.WithTimeoutResult(ctx, criCallTimeout, func(ctx context.Context) (*runtimeapi.ListContainersResponse, error) {
		return n.CRI.ListContainers(ctx, &runtimeapi.ListContainersRequest{})
	})
	if err != nil {
		return nil, err
	}
	var leaks []Leak
	for _, ctr := range resp.GetContainers() {
		leaks = append(leaks, Leak{Kind: "cri container", Target: ctr.GetId()})
	}
	return leaks, nil
}

func (n *Node) leakedProcesses(context.Context) ([]Leak, error) {
	var leaks []Leak
	for _, group := range []string{n.Cgroups.Shims, n.Cgroups.Pods} {
		cgroup, err := cgroup2.Load(group)
		if err != nil {
			return nil, err
		}
		pids, err := cgroup.Procs(true)
		if err != nil {
			return nil, err
		}
		for _, pid := range pids {
			leaks = append(leaks, Leak{Kind: "process", Target: fmt.Sprintf("pid %d in %s", pid, group)})
		}
	}
	return leaks, nil
}

func (n *Node) leakedChildCgroups(context.Context) ([]Leak, error) {
	var leaks []Leak
	for _, group := range []string{n.Cgroups.Shims, n.Cgroups.Pods} {
		entries, err := os.ReadDir(filepath.Join(cgroupMount, group))
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			if entry.IsDir() {
				leaks = append(leaks, Leak{Kind: "cgroup", Target: filepath.Join(group, entry.Name())})
			}
		}
	}
	return leaks, nil
}

func (n *Node) leakedMounts(context.Context) ([]Leak, error) {
	mounts, err := mountinfo.GetMounts(mountinfo.PrefixFilter(n.cfg.Dir))
	var leaks []Leak
	for _, mount := range mounts {
		leaks = append(leaks, Leak{Kind: "mount", Target: mount.Mountpoint})
	}
	return leaks, err
}

func (n *Node) leakedPodIPs(context.Context) ([]Leak, error) {
	entries, err := os.ReadDir(filepath.Join(n.ipamDir(), cniNetwork))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var leaks []Leak
	for _, entry := range entries {
		if _, err := netip.ParseAddr(entry.Name()); err == nil {
			leaks = append(leaks, Leak{Kind: "pod ip", Target: entry.Name()})
		}
	}
	return leaks, err
}

func (n *Node) leakedShimSockets(context.Context) ([]Leak, error) {
	entries, err := os.ReadDir(n.shimSockets())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var leaks []Leak
	for _, entry := range entries {
		leaks = append(leaks, Leak{Kind: "shim socket", Target: filepath.Join(n.shimSockets(), entry.Name())})
	}
	return leaks, err
}
