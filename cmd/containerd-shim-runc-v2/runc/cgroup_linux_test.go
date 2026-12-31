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
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/containerd/cgroups/v3"
)

func TestResolveCgroupsPath(t *testing.T) {
	for _, tc := range []struct {
		name    string
		input   string
		want    string
		wantErr bool
	}{
		{name: "absolute", input: "/foo/bar", want: "/foo/bar"},
		{name: "systemd system slice", input: "system.slice:docker:1234", want: "/system.slice/docker-1234.scope"},
		{name: "systemd user slice", input: "user-1000.slice:docker:1234", want: "/user.slice/user-1000.slice/docker-1234.scope"},
		{name: "systemd root slice", input: "-.slice:docker:1234", want: "/docker-1234.scope"},
		{name: "systemd root slice dash", input: "-:runc:foo", want: "/runc-foo.scope"},
		{name: "systemd empty slice", input: ":runc:foo", want: "/system.slice/runc-foo.scope"},
		{name: "systemd slice unit", input: "foo.slice:runc:foo-bar.slice", want: "/foo.slice/foo-bar.slice"},
		{name: "systemd nested slice component", input: "foo.slice-bar.slice:docker:1234", want: "/foo.slice.slice/foo.slice-bar.slice/docker-1234.scope"},
		{name: "empty", input: "", wantErr: true},
		{name: "relative", input: "foo/bar", wantErr: true},
		{name: "two parts", input: "system.slice:docker", wantErr: true},
		{name: "empty prefix", input: "system.slice::1234", wantErr: true},
		{name: "invalid slice", input: "-test.slice:docker:1234", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveCgroupsPath(tc.input)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %q", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("expected %q, got %q", tc.want, got)
			}
		})
	}
}

func TestSliceToPath(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"-.slice", ""},
		{"-", ""},
		{"system.slice", "system.slice"},
		{"user-1000.slice", "user.slice/user-1000.slice"},
		{"foo-bar-baz.slice", "foo.slice/foo-bar.slice/foo-bar-baz.slice"},
		{"foo.slice-bar.slice", "foo.slice.slice/foo.slice-bar.slice"},
		{"machine.slice", "machine.slice"},
	} {
		got, err := sliceToPath(tc.in)
		if err != nil {
			t.Errorf("sliceToPath(%q) returned error: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("sliceToPath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	for _, in := range []string{"", ".slice", "-test.slice", "test--a.slice", "foo/bar.slice"} {
		if _, err := sliceToPath(in); err == nil {
			t.Errorf("sliceToPath(%q) expected error", in)
		}
	}
}

func TestIsUnder(t *testing.T) {
	for _, tc := range []struct {
		root, path string
		want       bool
	}{
		{"/a", "/a", true},
		{"/a", "/a/b", true},
		{"/a", "/ab", false},
		{"/", "/a", true},
		{"/a/", "/a/b", true},
		{"/a/b", "/a", false},
	} {
		if got := isUnder(tc.root, tc.path); got != tc.want {
			t.Errorf("isUnder(%q, %q) = %v, want %v", tc.root, tc.path, got, tc.want)
		}
	}
}

func TestProcessCgroupPath(t *testing.T) {
	path, err := processCgroupPath(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(path, "/") {
		t.Fatalf("expected absolute path, got %q", path)
	}
}

func TestParseProcessCgroupPath(t *testing.T) {
	for _, tc := range []struct {
		name string
		data string
		want string
	}{
		{name: "v1 root", data: "12:hugetlb:/\n11:perf_event:/\n", want: "/"},
		{name: "v1 path", data: "10:memory:/docker/abc\n9:pids:/docker/abc\n", want: "/docker/abc"},
		{name: "unified", data: "0::/system.slice/foo.scope\n", want: "/system.slice/foo.scope"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseProcessCgroupPath(tc.data, 1)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("expected %q, got %q", tc.want, got)
			}
		})
	}

	if _, err := parseProcessCgroupPath("", 1); err == nil {
		t.Fatal("expected error for empty cgroup file")
	}
}

func TestLoadStatsCgroupErrors(t *testing.T) {
	if cgroups.Mode() != cgroups.Unified {
		t.Skip("requires cgroup v2")
	}
	tmp := t.TempDir()

	// Missing config.json.
	if _, err := loadStatsCgroup(context.Background(), tmp, os.Getpid()); err == nil {
		t.Fatal("expected error for missing config.json")
	}

	// Empty cgroupsPath.
	if err := os.WriteFile(filepath.Join(tmp, "config.json"), []byte(`{"linux":{"cgroupsPath":""}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadStatsCgroup(context.Background(), tmp, os.Getpid()); err == nil {
		t.Fatal("expected error for empty cgroupsPath")
	}

	// Path that does not contain the init process.
	if err := os.WriteFile(filepath.Join(tmp, "config.json"), []byte(`{"linux":{"cgroupsPath":"/definitely-not-under"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadStatsCgroup(context.Background(), tmp, os.Getpid()); err == nil {
		t.Fatal("expected error for path outside the init cgroup")
	}
}
