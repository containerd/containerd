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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCgroupPath(t *testing.T) {
	for _, test := range []struct {
		desc      string
		parent    string
		expected  string
		expectErr bool
	}{
		{
			desc:     "cgroupfs: should return the parent as is",
			parent:   "/kubepods/burstable/pod1234",
			expected: "/kubepods/burstable/pod1234",
		},
		{
			desc:     "cgroupfs: should return the parent with a trailing slash as is",
			parent:   "/kubepods/burstable/pod1234/",
			expected: "/kubepods/burstable/pod1234/",
		},
		{
			desc:     "cgroupfs: should return the root as is",
			parent:   "/",
			expected: "/",
		},
		{
			desc:      "systemd: multiple sequential hyphens are not allowed",
			parent:    "foo--bar.slice",
			expectErr: true,
		},
		{
			desc:      "systemd: leading hyphen is not allowed",
			parent:    "-bar.slice",
			expectErr: true,
		},
		{
			desc:      "systemd: trailing hyphen is not allowed",
			parent:    "bar-.slice",
			expectErr: true,
		},
		{
			desc:     "systemd: must map -.slice to the root",
			parent:   "-.slice",
			expected: "/",
		},
		{
			desc:     "systemd: no parent",
			parent:   "foo.slice",
			expected: "/foo.slice",
		},
		{
			desc:     "systemd: should expand parent",
			parent:   "foo-bar.slice",
			expected: "/foo.slice/foo-bar.slice",
		},
		{
			desc:     "systemd: should expand a kubelet pod slice",
			parent:   "kubepods-burstable-pod1234.slice",
			expected: "/kubepods.slice/kubepods-burstable.slice/kubepods-burstable-pod1234.slice",
		},
		{
			desc:     "systemd: should expand a slice name with a leading slash",
			parent:   "/containerd-test.slice",
			expected: "/containerd.slice/containerd-test.slice",
		},
		{
			desc:      "systemd: should reject an invalid last element of a path",
			parent:    "/a.slice/b--c.slice",
			expectErr: true,
		},
		{
			desc:     "systemd: should expand the last slice of a slice path",
			parent:   "/a.slice/b.slice",
			expected: "/b.slice",
		},
		{
			desc:     "systemd: should expand the last slice of a slice path with a trailing slash",
			parent:   "/a.slice/b-c.slice/",
			expected: "/b.slice/b-c.slice",
		},
		{
			desc:     "systemd: should expand a slice name with a trailing slash",
			parent:   "/foo-bar.slice/",
			expected: "/foo.slice/foo-bar.slice",
		},
		{
			desc:     "systemd: should return an absolute path for a relative slice path",
			parent:   "foo.slice/foo-bar.slice",
			expected: "/foo.slice/foo-bar.slice",
		},
		{
			desc:     "systemd: should return an expanded slice path as is",
			parent:   "/kubepods.slice/kubepods-pod1234.slice",
			expected: "/kubepods.slice/kubepods-pod1234.slice",
		},
		{
			desc:     "systemd: should return a rootless expanded parent as is",
			parent:   "/user.slice/user-1001.slice/user@1001.service/kubepods.slice/kubepods-pod1234.slice",
			expected: "/user.slice/user-1001.slice/user@1001.service/kubepods.slice/kubepods-pod1234.slice",
		},
		{
			desc:     "systemd: should return a rootless expanded parent with a trailing slash without the slash",
			parent:   "/user.slice/user-1001.slice/user@1001.service/kubepods.slice/kubepods-pod1234.slice/",
			expected: "/user.slice/user-1001.slice/user@1001.service/kubepods.slice/kubepods-pod1234.slice",
		},
		{
			desc:     "systemd: should expand a parent under a manager that is not expanded",
			parent:   "/user.slice/user-1001.slice/user@1001.service/kubepods-pod1234.slice",
			expected: "/kubepods.slice/kubepods-pod1234.slice",
		},
	} {
		t.Run(test.desc, func(t *testing.T) {
			got, err := CgroupPath(test.parent)
			if test.expectErr {
				require.ErrorContains(t, err, "invalid slice name")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.expected, got)
		})
	}
}

func TestExpandSliceRejectsPathSeparator(t *testing.T) {
	_, err := expandSlice("foo.slice/foo-bar.slice")
	require.ErrorContains(t, err, "invalid slice name: foo.slice/foo-bar.slice")
}
