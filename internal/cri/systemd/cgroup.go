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

package systemd

import (
	"fmt"
	"path"
	"strings"
)

// CgroupPath returns the cgroup path of a cgroup parent, relative to the cgroup mount.
// Cgroupfs parent, such as /kubepods/burstable/pod1234, is returned as is.
// Rootless already resolved systemd parent /user.slice/kubepoods.slice/kubepods-pod123.slice is returned as is.
// only the last element is expanded and b.slice/b-foo.slice is returned.
func CgroupPath(parent string) (string, error) {
	base := path.Base(parent)
	if !strings.HasSuffix(base, ".slice") {
		return parent, nil
	}

	if strings.LastIndex(parent, "/") > 0 {
		// Assume already resolved rootless systemd.
		return parent, nil
	}
	return expandSlice(base)
}

// systemd represents slice hierarchy using `-`, so we need to follow suit when
// generating the path of slice. Essentially, test-a-b.slice becomes
// /test.slice/test-a.slice/test-a-b.slice.
func expandSlice(slice string) (string, error) {
	suffix := ".slice"
	// Path-separators are not allowed.
	if strings.Contains(slice, "/") {
		return "", fmt.Errorf("invalid slice name: %s", slice)
	}

	var (
		path   strings.Builder
		prefix string
	)
	sliceName := strings.TrimSuffix(slice, suffix)
	// If input was -.slice, we should just return root now.
	if sliceName == "-" {
		return "/", nil
	}
	for component := range strings.SplitSeq(sliceName, "-") {
		// test--a.slice isn't permitted, nor is -test.slice.
		if component == "" {
			return "", fmt.Errorf("invalid slice name: %s", slice)
		}

		// Append the component to the path and to the prefix.
		path.WriteString("/" + prefix + component + suffix)
		prefix += component + "-"
	}
	return path.String(), nil
}
