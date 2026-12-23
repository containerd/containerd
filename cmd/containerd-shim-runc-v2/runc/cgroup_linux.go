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

package runc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/containerd/cgroups/v3"
	cgroupsv2 "github.com/containerd/cgroups/v3/cgroup2"
)

// loadStatsCgroup loads the container's cgroup root from the bundle's OCI
// spec. It returns an error if the path cannot be resolved, if the cgroup does
// not exist, or if the init process is not under the resolved root. Callers
// should fall back to loadProcessCgroup on error.
func loadStatsCgroup(ctx context.Context, bundle string, pid int) (cg any, err error) {
	if cgroups.Mode() != cgroups.Unified {
		return nil, errors.New("spec-based stats cgroup requires cgroup v2")
	}
	spec, err := readSpec(bundle)
	if err != nil {
		return nil, err
	}
	if spec.Linux == nil || spec.Linux.CgroupsPath == "" {
		return nil, errors.New("spec has no linux.cgroupsPath")
	}
	path, err := resolveCgroupsPath(spec.Linux.CgroupsPath)
	if err != nil {
		return nil, err
	}
	if path == "/" {
		return nil, errors.New("refusing to use cgroup root /")
	}
	initPath, err := processCgroupPath(pid)
	if err != nil {
		return nil, err
	}
	if !isUnder(path, initPath) {
		return nil, fmt.Errorf("init cgroup %q is not under container cgroup %q", initPath, path)
	}
	cg, err = cgroupsv2.Load(path)
	if err != nil {
		return nil, err
	}
	return cg, nil
}

// resolveCgroupsPath resolves the OCI linux.cgroupsPath to an absolute cgroup
// path. It supports plain absolute paths and the "slice:prefix:name" form used
// by the systemd cgroup driver.
func resolveCgroupsPath(p string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "", errors.New("empty cgroups path")
	}
	if filepath.IsAbs(p) {
		return filepath.Clean(p), nil
	}
	parts := strings.Split(p, ":")
	if len(parts) == 3 && parts[1] != "" && parts[2] != "" {
		slice := parts[0]
		if slice == "" {
			slice = "system.slice"
		}
		slicePath, err := sliceToPath(slice)
		if err != nil {
			return "", err
		}
		unit := parts[1] + "-" + parts[2] + ".scope"
		if strings.HasSuffix(parts[2], ".slice") {
			unit = parts[2]
		}
		return filepath.Join("/", slicePath, unit), nil
	}
	return "", fmt.Errorf("unsupported cgroups path %q", p)
}

// sliceToPath converts a systemd slice name such as "user-1000.slice" to its
// cgroup path, "user.slice/user-1000.slice". It follows the same expansion as
// systemd's ExpandSlice, including the root slice "-.slice" mapping to "".
func sliceToPath(slice string) (string, error) {
	const suffix = ".slice"
	if slice == "-" {
		return "", nil
	}
	if len(slice) < len(suffix) || !strings.HasSuffix(slice, suffix) {
		return "", fmt.Errorf("invalid slice name: %s", slice)
	}
	if strings.Contains(slice, "/") {
		return "", fmt.Errorf("invalid slice name: %s", slice)
	}
	name := strings.TrimSuffix(slice, suffix)
	if name == "-" {
		return "", nil
	}
	var (
		components []string
		prefix     string
	)
	for component := range strings.SplitSeq(name, "-") {
		if component == "" {
			return "", fmt.Errorf("invalid slice name: %s", slice)
		}
		components = append(components, prefix+component+suffix)
		prefix += component + "-"
	}
	return strings.Join(components, "/"), nil
}

// processCgroupPath returns the cgroup path of pid as seen by the shim, in the
// form used by /proc/<pid>/cgroup (for example "/system.slice/foo.scope").
func processCgroupPath(pid int) (string, error) {
	if cgroups.Mode() == cgroups.Unified {
		return cgroupsv2.PidGroupPath(pid)
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
	if err != nil {
		return "", err
	}
	return parseProcessCgroupPath(string(data), pid)
}

// parseProcessCgroupPath parses the contents of /proc/<pid>/cgroup and returns
// the first non-empty cgroup path. A v1 process can legitimately be in "/" in
// every hierarchy, so "/" is a valid result.
func parseProcessCgroupPath(data string, pid int) (string, error) {
	for line := range strings.SplitSeq(strings.TrimSpace(data), "\n") {
		parts := strings.SplitN(line, ":", 3)
		if len(parts) == 3 && parts[2] != "" {
			return parts[2], nil
		}
	}
	return "", fmt.Errorf("no cgroup path for pid %d", pid)
}

// isUnder reports whether path is root or a descendant of root.
func isUnder(root, path string) bool {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	if root == "/" {
		return true
	}
	return path == root || strings.HasPrefix(path, root+"/")
}
