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

package blockfile

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/pkg/testutil"
	"github.com/containerd/errdefs"
)

func TestBlockfileRejectsMountedParentAndAllowsReadOnlyView(t *testing.T) {
	testutil.RequiresRoot(t)

	ctx := context.Background()
	opts, err := setupSnapshotter(t)
	if err != nil {
		t.Fatalf("setupSnapshotter failed: %v", err)
	}

	sn, err := NewSnapshotter(filepath.Join(t.TempDir(), "root"), opts...)
	if err != nil {
		t.Fatalf("NewSnapshotter failed: %v", err)
	}
	defer sn.Close()

	// 1. Prepare active parent snapshot and mount it rw.
	mounts, err := sn.Prepare(ctx, "active-parent", "")
	if err != nil {
		t.Fatalf("Prepare active-parent failed: %v", err)
	}

	rwTarget := t.TempDir()
	if err := mount.All(mounts, rwTarget); err != nil {
		t.Fatalf("mount rw failed: %v", err)
	}
	mountedRW := true
	defer func() {
		if mountedRW {
			_ = mount.UnmountAll(rwTarget, 0)
		}
	}()

	if err := os.WriteFile(filepath.Join(rwTarget, "layer-a.txt"), []byte("from-parent"), 0644); err != nil {
		t.Fatalf("write to mounted snapshot failed: %v", err)
	}

	// 2. Commit while still mounted rw must fail with ErrFailedPrecondition.
	if err := sn.Commit(ctx, "committed-parent", "active-parent"); !errors.Is(err, errdefs.ErrFailedPrecondition) {
		t.Fatalf("expected Commit while mounted rw to fail with ErrFailedPrecondition, got: %v", err)
	}

	// 3. Unmount cleanly, then Commit must succeed.
	if err := mount.UnmountAll(rwTarget, 0); err != nil {
		t.Fatalf("unmount rw failed: %v", err)
	}
	mountedRW = false

	if err := sn.Commit(ctx, "committed-parent", "active-parent"); err != nil {
		t.Fatalf("Commit after clean unmount failed: %v", err)
	}

	// 4. Mount committed parent rw again (simulating a leaked rw mount in another namespace).
	parentRW := []mount.Mount{
		{
			Type:    mounts[0].Type,
			Source:  mounts[0].Source,
			Options: mounts[0].Options,
		},
	}
	if err := mount.All(parentRW, rwTarget); err != nil {
		t.Fatalf("remount parent rw failed: %v", err)
	}
	mountedRW = true

	// Prepare child while parent is mounted rw must fail with ErrFailedPrecondition.
	if _, err := sn.Prepare(ctx, "active-child-fail", "committed-parent"); !errors.Is(err, errdefs.ErrFailedPrecondition) {
		t.Fatalf("expected Prepare while parent mounted rw to fail with ErrFailedPrecondition, got: %v", err)
	}

	if err := mount.UnmountAll(rwTarget, 0); err != nil {
		t.Fatalf("unmount remounted parent failed: %v", err)
	}
	mountedRW = false

	// 5. Mount committed parent read-only via View; Prepare child must still succeed!
	viewMounts, err := sn.View(ctx, "view-parent", "committed-parent")
	if err != nil {
		t.Fatalf("View committed-parent failed: %v", err)
	}
	roTarget := t.TempDir()
	if err := mount.All(viewMounts, roTarget); err != nil {
		t.Fatalf("mount ro view failed: %v", err)
	}
	defer func() {
		_ = mount.UnmountAll(roTarget, 0)
	}()

	childMounts, err := sn.Prepare(ctx, "active-child-ok", "committed-parent")
	if err != nil {
		t.Fatalf("expected Prepare while parent mounted ro to succeed, got: %v", err)
	}

	// Verify copied child actually contains the parent file cleanly.
	childTarget := t.TempDir()
	if err := mount.All(childMounts, childTarget); err != nil {
		t.Fatalf("mount child failed: %v", err)
	}
	defer func() {
		_ = mount.UnmountAll(childTarget, 0)
	}()

	got, err := os.ReadFile(filepath.Join(childTarget, "layer-a.txt"))
	if err != nil {
		t.Fatalf("expected parent file in child snapshot, got error: %v", err)
	}
	if string(got) != "from-parent" {
		t.Fatalf("unexpected child file contents: %q", string(got))
	}
}
