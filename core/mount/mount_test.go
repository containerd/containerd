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

package mount

import (
	"reflect"
	"slices"
	"testing"

	// required for `-test.root` flag not to fail
	_ "github.com/containerd/continuity/testutil"
)

func TestReadonlyMounts(t *testing.T) {
	testCases := []struct {
		desc     string
		input    []Mount
		expected []Mount
	}{
		{
			desc:     "empty slice",
			input:    []Mount{},
			expected: []Mount{},
		},
		{
			desc: "removes `upperdir` and `workdir` from overlay mounts, appends upper layer to lower",
			input: []Mount{
				{
					Type:   "overlay",
					Source: "overlay",
					Options: []string{
						"index=off",
						"workdir=/path/to/snapshots/4/work",
						"upperdir=/path/to/snapshots/4/fs",
						"lowerdir=/path/to/snapshots/1/fs",
					},
				},
				{
					Type:   "overlay",
					Source: "overlay",
					Options: []string{
						"index=on",
						"lowerdir=/another/path/to/snapshots/2/fs",
					},
				},
			},
			expected: []Mount{
				{
					Type:   "overlay",
					Source: "overlay",
					Options: []string{
						"index=off",
						"lowerdir=/path/to/snapshots/4/fs:/path/to/snapshots/1/fs",
					},
				},
				{
					Type:   "overlay",
					Source: "overlay",
					Options: []string{
						"index=on",
						"lowerdir=/another/path/to/snapshots/2/fs",
					},
				},
			},
		},
		{
			desc: "overlay options packed into a comma-joined string are still made readonly",
			input: []Mount{
				{
					Type:   "overlay",
					Source: "overlay",
					Options: []string{
						"index=off,workdir=/path/to/snapshots/4/work,upperdir=/path/to/snapshots/4/fs,lowerdir=/path/to/snapshots/1/fs",
					},
				},
			},
			expected: []Mount{
				{
					Type:   "overlay",
					Source: "overlay",
					Options: []string{
						"index=off",
						"lowerdir=/path/to/snapshots/4/fs:/path/to/snapshots/1/fs",
					},
				},
			},
		},
		{
			desc: "multi-range uidmap/gidmap values are removed whole, not split on their commas",
			input: []Mount{
				{
					Type:   "overlay",
					Source: "overlay",
					Options: []string{
						"uidmap=0:666:1000,1000:6666:64536",
						"gidmap=0:888:1000,1000:8888:64536",
						"workdir=/path/to/snapshots/4/work",
						"upperdir=/path/to/snapshots/4/fs",
						"lowerdir=/path/to/snapshots/1/fs",
					},
				},
				{
					Type:   "overlay",
					Source: "overlay",
					Options: []string{
						"uidmap=0:666:1000,1000:6666:64536,upperdir=/path/to/snapshots/4/fs,lowerdir=/path/to/snapshots/1/fs",
					},
				},
			},
			expected: []Mount{
				{
					Type:   "overlay",
					Source: "overlay",
					Options: []string{
						"lowerdir=/path/to/snapshots/4/fs:/path/to/snapshots/1/fs",
					},
				},
				{
					Type:   "overlay",
					Source: "overlay",
					Options: []string{
						"lowerdir=/path/to/snapshots/4/fs:/path/to/snapshots/1/fs",
					},
				},
			},
		},
		{
			desc: "escaped comma in an upperdir path is not an option separator",
			input: []Mount{
				{
					Type:   "overlay",
					Source: "overlay",
					Options: []string{
						`upperdir=/path/to/snap\,shots,lowerdir=/path/to/snapshots/1/fs`,
					},
				},
			},
			expected: []Mount{
				{
					Type:   "overlay",
					Source: "overlay",
					Options: []string{
						`lowerdir=/path/to/snap\,shots:/path/to/snapshots/1/fs`,
					},
				},
			},
		},
		{
			desc: "trailing and consecutive commas in a packed fragment produce no empty options",
			input: []Mount{
				{
					Type:   "overlay",
					Source: "overlay",
					Options: []string{
						"lowerdir=/path/to/snapshots/1/fs,workdir=/path/to/snapshots/4/work,upperdir=/path/to/snapshots/4/fs,",
					},
				},
				{
					Type:   "overlay",
					Source: "overlay",
					Options: []string{
						"lowerdir=/path/to/snapshots/1/fs,,upperdir=/path/to/snapshots/4/fs",
					},
				},
			},
			expected: []Mount{
				{
					Type:   "overlay",
					Source: "overlay",
					Options: []string{
						"lowerdir=/path/to/snapshots/4/fs:/path/to/snapshots/1/fs",
					},
				},
				{
					Type:   "overlay",
					Source: "overlay",
					Options: []string{
						"lowerdir=/path/to/snapshots/4/fs:/path/to/snapshots/1/fs",
					},
				},
			},
		},
		{
			desc: "removes `rw` and appends `ro` (once) to other mount types",
			input: []Mount{
				{
					Type:   "mount-without-rw",
					Source: "",
					Options: []string{
						"index=off",
						"workdir=/path/to/other/snapshots/work",
						"upperdir=/path/to/other/snapshots/2",
						"lowerdir=/path/to/other/snapshots/1",
					},
				},
				{
					Type:   "mount-with-rw",
					Source: "",
					Options: []string{
						"an-option=a-value",
						"another_opt=/another/value",
						"rw",
					},
				},
				{
					Type:   "mount-with-ro",
					Source: "",
					Options: []string{
						"an-option=a-value",
						"another_opt=/another/value",
						"ro",
					},
				},
			},
			expected: []Mount{
				{
					Type:   "mount-without-rw",
					Source: "",
					Options: []string{
						"index=off",
						"workdir=/path/to/other/snapshots/work",
						"upperdir=/path/to/other/snapshots/2",
						"lowerdir=/path/to/other/snapshots/1",
						"ro",
					},
				},
				{
					Type:   "mount-with-rw",
					Source: "",
					Options: []string{
						"an-option=a-value",
						"another_opt=/another/value",
						"ro",
					},
				},
				{
					Type:   "mount-with-ro",
					Source: "",
					Options: []string{
						"an-option=a-value",
						"another_opt=/another/value",
						"ro",
					},
				},
			},
		},
	}

	for _, tc := range testCases {
		original := clone(tc.input)
		actual := readonlyMounts(tc.input)
		if !reflect.DeepEqual(actual, tc.expected) {
			t.Fatalf("incorrectly modified mounts: %s.\n\n Expected: %v\n\n Actual: %v", tc.desc, tc.expected, actual)
		}
		if !reflect.DeepEqual(original, tc.input) {
			t.Fatalf("modified original mounts: %s.\n\n Expected: %v\n\n Actual: %v", tc.desc, original, tc.input)
		}
		assertNoMountAlias(t, tc.desc, actual, tc.input, original)
	}
}

func TestMountReadOnly(t *testing.T) {
	testCases := []struct {
		desc     string
		mount    Mount
		expected bool
	}{
		{
			desc:     "erofs is always read-only",
			mount:    Mount{Type: "erofs", Source: "/path/to/layer.erofs", Options: []string{"loop"}},
			expected: true,
		},
		{
			desc:     "overlay without upperdir is read-only",
			mount:    Mount{Type: "overlay", Source: "overlay", Options: []string{"lowerdir=/lower"}},
			expected: true,
		},
		{
			desc:     "overlay with upperdir is writable",
			mount:    Mount{Type: "overlay", Source: "overlay", Options: []string{"lowerdir=/lower", "upperdir=/upper"}},
			expected: false,
		},
		{
			desc:     "overlay with upperdir packed into a comma-joined options string is writable",
			mount:    Mount{Type: "overlay", Source: "overlay", Options: []string{"lowerdir=/lower,upperdir=/upper,workdir=/work"}},
			expected: false,
		},
		{
			desc:     "type modifiers are stripped before matching overlay",
			mount:    Mount{Type: "format/mkdir/overlay", Source: "overlay", Options: []string{"lowerdir=/lower"}},
			expected: true,
		},
		{
			desc:     "type modifiers are stripped, overlay with upperdir still writable",
			mount:    Mount{Type: "format/mkdir/overlay", Source: "overlay", Options: []string{"upperdir=/upper"}},
			expected: false,
		},
		{
			desc:     "overlay with an explicit `ro` option is read-only despite upperdir",
			mount:    Mount{Type: "overlay", Source: "overlay", Options: []string{"lowerdir=/lower", "upperdir=/upper", "ro"}},
			expected: true,
		},
		{
			desc:     "overlay `ro` packed into a comma-joined options string is read-only",
			mount:    Mount{Type: "overlay", Source: "overlay", Options: []string{"lowerdir=/lower,upperdir=/upper,ro"}},
			expected: true,
		},
		{
			desc:     "other types are read-only only with the `ro` option",
			mount:    Mount{Type: "bind", Source: "/path", Options: []string{"ro", "rbind"}},
			expected: true,
		},
		{
			desc:     "other types are writable without the `ro` option",
			mount:    Mount{Type: "bind", Source: "/path", Options: []string{"rbind"}},
			expected: false,
		},
	}

	for _, tc := range testCases {
		if got := tc.mount.ReadOnly(); got != tc.expected {
			t.Errorf("%s: ReadOnly() = %v, want %v", tc.desc, got, tc.expected)
		}
	}
}

func TestRemoveVolatileTempMount(t *testing.T) {
	testCases := []struct {
		desc     string
		input    []Mount
		expected []Mount
	}{
		{
			desc: "remove volatile option from overlay mounts, ignore non overlay",
			input: []Mount{
				{
					Type:   "overlay",
					Source: "overlay",
					Options: []string{
						"index=off",
						"workdir=/path/to/snapshots/4/work",
						"upperdir=/path/to/snapshots/4/fs",
						"lowerdir=/path/to/snapshots/1/fs",
						"volatile",
					},
				},
				{
					Type:   "underlay",
					Source: "underlay",
					Options: []string{
						"index=on",
						"lowerdir=/another/path/to/snapshots/2/fs",
						"volatile",
					},
				},
			},
			expected: []Mount{
				{
					Type:   "overlay",
					Source: "overlay",
					Options: []string{
						"index=off",
						"workdir=/path/to/snapshots/4/work",
						"upperdir=/path/to/snapshots/4/fs",
						"lowerdir=/path/to/snapshots/1/fs",
					},
				},
				{
					Type:   "underlay",
					Source: "underlay",
					Options: []string{
						"index=on",
						"lowerdir=/another/path/to/snapshots/2/fs",
						"volatile",
					},
				},
			},
		},
		{
			desc: "remove fsync=volatile option from overlay mounts, ignore non overlay",
			input: []Mount{
				{
					Type:   "overlay",
					Source: "overlay",
					Options: []string{
						"index=off",
						"workdir=/path/to/snapshots/4/work",
						"upperdir=/path/to/snapshots/4/fs",
						"lowerdir=/path/to/snapshots/1/fs",
						"fsync=volatile",
					},
				},
				{
					Type:   "underlay",
					Source: "underlay",
					Options: []string{
						"index=on",
						"lowerdir=/another/path/to/snapshots/2/fs",
						"fsync=volatile",
					},
				},
			},
			expected: []Mount{
				{
					Type:   "overlay",
					Source: "overlay",
					Options: []string{
						"index=off",
						"workdir=/path/to/snapshots/4/work",
						"upperdir=/path/to/snapshots/4/fs",
						"lowerdir=/path/to/snapshots/1/fs",
					},
				},
				{
					Type:   "underlay",
					Source: "underlay",
					Options: []string{
						"index=on",
						"lowerdir=/another/path/to/snapshots/2/fs",
						"fsync=volatile",
					},
				},
			},
		},
		{
			desc: "return input when no volatile options on overlay",
			input: []Mount{
				{
					Type:   "overlay",
					Source: "overlay",
					Options: []string{
						"index=off",
						"workdir=/path/to/snapshots/4/work",
						"upperdir=/path/to/snapshots/4/fs",
						"lowerdir=/path/to/snapshots/1/fs",
					},
				},
				{
					Type:   "underlay",
					Source: "underlay",
					Options: []string{
						"index=on",
						"lowerdir=/another/path/to/snapshots/2/fs",
						"volatile",
					},
				},
			},
			expected: []Mount{
				{
					Type:   "overlay",
					Source: "overlay",
					Options: []string{
						"index=off",
						"workdir=/path/to/snapshots/4/work",
						"upperdir=/path/to/snapshots/4/fs",
						"lowerdir=/path/to/snapshots/1/fs",
					},
				},
				{
					Type:   "underlay",
					Source: "underlay",
					Options: []string{
						"index=on",
						"lowerdir=/another/path/to/snapshots/2/fs",
						"volatile",
					},
				},
			},
		},
		{
			desc: "remove multiple volatile options from overlay mounts",
			input: []Mount{
				{
					Type:   "overlay",
					Source: "overlay",
					Options: []string{
						"index=off",
						"volatile",
						"fsync=volatile",
						"lowerdir=/path/to/snapshots/1/fs",
					},
				},
			},
			expected: []Mount{
				{
					Type:   "overlay",
					Source: "overlay",
					Options: []string{
						"index=off",
						"lowerdir=/path/to/snapshots/1/fs",
					},
				},
			},
		},
	}

	for _, tc := range testCases {
		original := clone(tc.input)
		actual := RemoveVolatileOption(tc.input)
		if !reflect.DeepEqual(actual, tc.expected) {
			t.Fatalf("incorrectly modified mounts: %s.\n\n Expected: %v\n\n, Actual: %v", tc.desc, tc.expected, actual)
		}
		if !reflect.DeepEqual(original, tc.input) {
			t.Fatalf("modified original mounts: %s.\n\n Expected: %v\n\n, Actual: %v", tc.desc, original, tc.input)
		}
		if !reflect.DeepEqual(actual, original) {
			assertNoMountAlias(t, tc.desc, actual, tc.input, original)
		}
	}
}

func TestRemoveIDMapOption(t *testing.T) {
	testCases := []struct {
		desc     string
		input    []Mount
		expected []Mount
	}{
		{
			desc: "remove idmap options",
			input: []Mount{
				{
					Type:   "overlay",
					Source: "overlay",
					Options: []string{
						"index=off",
						"uidmap=0:1000:1",
						"gidmap=0:1000:1",
						"lowerdir=/path/to/snapshots/1/fs",
					},
				},
			},
			expected: []Mount{
				{
					Type:   "overlay",
					Source: "overlay",
					Options: []string{
						"index=off",
						"lowerdir=/path/to/snapshots/1/fs",
					},
				},
			},
		},
		{
			desc: "remove idmapping options",
			input: []Mount{
				{
					Type:   "fuse-overlayfs",
					Source: "overlay",
					Options: []string{
						"index=off",
						"uidmapping=0:1000:1",
						"gidmapping=0:1000:1",
						"lowerdir=/path/to/snapshots/1/fs",
					},
				},
			},
			expected: []Mount{
				{
					Type:   "fuse-overlayfs",
					Source: "overlay",
					Options: []string{
						"index=off",
						"lowerdir=/path/to/snapshots/1/fs",
					},
				},
			},
		},
		{
			desc: "return input when no idmap options",
			input: []Mount{
				{
					Type:   "bind",
					Source: "/path/to/source",
					Options: []string{
						"rbind",
						"ro",
					},
				},
			},
			expected: []Mount{
				{
					Type:   "bind",
					Source: "/path/to/source",
					Options: []string{
						"rbind",
						"ro",
					},
				},
			},
		},
	}

	for _, tc := range testCases {
		original := clone(tc.input)
		actual := RemoveIDMapOption(tc.input)
		if !reflect.DeepEqual(actual, tc.expected) {
			t.Fatalf("incorrectly modified mounts: %s.\n\n Expected: %v\n\n Actual: %v", tc.desc, tc.expected, actual)
		}
		if !reflect.DeepEqual(original, tc.input) {
			t.Fatalf("modified original mounts: %s.\n\n Expected: %v\n\n Actual: %v", tc.desc, original, tc.input)
		}
		if !reflect.DeepEqual(actual, original) {
			assertNoMountAlias(t, tc.desc, actual, tc.input, original)
		}
	}
}

func assertNoMountAlias(t *testing.T, desc string, actual, input, original []Mount) {
	t.Helper()
	if len(actual) == 0 {
		return
	}
	actual[0].Source = "changed"
	if len(actual[0].Options) > 0 {
		actual[0].Options[0] = "changed"
	}
	if !reflect.DeepEqual(original, input) {
		t.Fatalf("returned mounts alias original mounts: %s.\n\n Expected: %v\n\n Actual: %v", desc, original, input)
	}
}

func clone(mounts []Mount) []Mount {
	out := slices.Clone(mounts)
	for i, m := range mounts {
		out[i].Options = slices.Clone(m.Options)
	}
	return out
}
