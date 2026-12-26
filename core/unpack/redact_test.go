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

package unpack

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/containerd/errdefs"
)

func TestRedactHostPaths(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
		want string
	}{
		{
			name: "snapshotter state directory",
			in:   "failed to create directory /var/lib/containerd/io.containerd.snapshotter.v1.overlayfs/snapshots/17/fs/etc: permission denied",
			want: "failed to create directory [redacted]/etc: permission denied",
		},
		{
			name: "multiple paths",
			in:   "open /var/lib/containerd/a/fs: no such file or directory, stat /var/lib/containerd/b: no such file",
			want: "open [redacted]/fs: no such file or directory, stat [redacted]/b: no such file",
		},
		{
			name: "path at message start",
			in:   "/var/lib/containerd/io.containerd.snapshotter.v1.erofs: is a directory",
			want: "[redacted]/io.containerd.snapshotter.v1.erofs: is a directory",
		},
		{
			name: "quoted path",
			in:   `mkdir "/var/lib/containerd/x/y": file exists`,
			want: `mkdir "[redacted]/y": file exists`,
		},
		{
			name: "image metadata preserved",
			in:   `failed to extract layer (application/vnd.oci.image.layer.v1.tar+gzip sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef) to overlayfs as "extract-123-0123456789abcdef": wrong diff id`,
			want: `failed to extract layer (application/vnd.oci.image.layer.v1.tar+gzip sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef) to overlayfs as "extract-123-0123456789abcdef": wrong diff id`,
		},
		{
			name: "registry URL preserved",
			in:   "failed to fetch https://registry.example.com/v2/library/nginx/blobs/sha256:abc: unexpected status code 404",
			want: "failed to fetch https://registry.example.com/v2/library/nginx/blobs/sha256:abc: unexpected status code 404",
		},
		{
			name: "relative path is best-effort untouched",
			in:   "tar: snapshots/17/fs/etc/passwd: cannot open",
			want: "tar: snapshots/17/fs/etc/passwd: cannot open",
		},
		{
			name: "layer entry name kept",
			in:   "mount callback failed on /var/lib/containerd/tmpmounts/containerd-mount2149231010: mkparent /var/lib/containerd/tmpmounts/containerd-mount2149231010/SR_1_002_POC: not a directory",
			want: "mount callback failed on [redacted]/containerd-mount2149231010: mkparent [redacted]/SR_1_002_POC: not a directory",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := redactHostPaths(tc.in); got != tc.want {
				t.Errorf("redactHostPaths(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestRedactError(t *testing.T) {
	ctx := context.Background()

	t.Run("nil error", func(t *testing.T) {
		if err := redactError(ctx, nil); err != nil {
			t.Fatalf("expected nil, got %v", err)
		}
	})

	t.Run("no paths returns the original error", func(t *testing.T) {
		err := errors.New("failed to fetch sha256:abc: unexpected status code 404")
		if got := redactError(ctx, err); got != err {
			t.Fatalf("expected the original error, got %v", got)
		}
	})

	t.Run("redacts paths and preserves classification", func(t *testing.T) {
		err := fmt.Errorf("stat %s: %w", "/var/lib/containerd/io.containerd.snapshotter.v1.overlayfs/snapshots/17/fs", errdefs.ErrNotFound)
		got := redactError(ctx, err)

		if got.Error() == err.Error() {
			t.Fatal("expected the message to be redacted")
		}
		if strings.Contains(got.Error(), "/var/lib") {
			t.Errorf("host path leaked: %v", got)
		}
		if !strings.Contains(got.Error(), "[redacted]") {
			t.Errorf("expected placeholder in message, got %v", got)
		}
		if !strings.Contains(got.Error(), "not found") {
			t.Errorf("expected the sentinel message to survive, got %v", got)
		}
		if !errdefs.IsNotFound(got) {
			t.Error("errdefs classification must survive redaction")
		}
		if !errors.Is(got, errdefs.ErrNotFound) {
			t.Error("errors.Is must survive redaction")
		}
		if !errors.Is(got, err) {
			t.Error("the wrapped error must stay reachable")
		}
	})
}
