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
	"time"

	"golang.org/x/sys/unix"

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

func TestCheckWritableLoopAttachmentNonExt4(t *testing.T) {
	testutil.RequiresRoot(t)

	img := filepath.Join(t.TempDir(), "raw.img")
	f, err := os.Create(img)
	if err != nil {
		t.Fatalf("failed to create raw image: %v", err)
	}
	if err := f.Truncate(1 << 20); err != nil {
		f.Close()
		t.Fatalf("failed to size raw image: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("failed to close raw image: %v", err)
	}

	// Non-ext4 image with no loop attached must pass.
	if err := ensureBlockFileClean(img); err != nil {
		t.Fatalf("expected detached non-ext4 image to pass, got: %v", err)
	}

	// Writable loop attachment must fail with ErrFailedPrecondition even though checkExt4Clean ignores non-ext4 images.
	rwLoop, err := mount.SetupLoop(img, mount.LoopParams{Readonly: false, Autoclear: true})
	if err != nil {
		t.Fatalf("failed to attach writable loop device: %v", err)
	}
	rwClosed := false
	t.Cleanup(func() {
		if !rwClosed {
			_ = rwLoop.Close()
		}
	})

	if err := ensureBlockFileClean(img); !errors.Is(err, errdefs.ErrFailedPrecondition) {
		t.Fatalf("expected writable loop attachment on non-ext4 image to fail with ErrFailedPrecondition, got: %v", err)
	}

	// Close writable loop and confirm autoclear detachment makes ensureBlockFileClean succeed.
	if err := rwLoop.Close(); err != nil {
		t.Fatalf("failed to close writable loop device: %v", err)
	}
	rwClosed = true
	if err := waitForBlockFileClean(context.Background(), img, 2*time.Second); err != nil {
		t.Fatalf("expected detached non-ext4 image to pass after closing writable loop, got: %v", err)
	}

	// Read-only loop attachment must be allowed.
	roLoop, err := mount.SetupLoop(img, mount.LoopParams{Readonly: true, Autoclear: true})
	if err != nil {
		t.Fatalf("failed to attach read-only loop device: %v", err)
	}
	roClosed := false
	t.Cleanup(func() {
		if !roClosed {
			_ = roLoop.Close()
		}
	})

	if err := ensureBlockFileClean(img); err != nil {
		t.Fatalf("expected read-only loop attachment on non-ext4 image to pass, got: %v", err)
	}

	if err := roLoop.Close(); err != nil {
		t.Fatalf("failed to close read-only loop device: %v", err)
	}
	roClosed = true
	if err := waitForBlockFileClean(context.Background(), img, 2*time.Second); err != nil {
		t.Fatalf("expected non-ext4 image to pass after detaching read-only loop, got: %v", err)
	}
}

func TestCheckWritableLoopAttachmentEnumerationErrors(t *testing.T) {
	dir := t.TempDir()
	img := filepath.Join(dir, "raw.img")
	if err := os.WriteFile(img, make([]byte, 4096), 0600); err != nil {
		t.Fatal(err)
	}

	missingSys := filepath.Join(dir, "missing-sys-block")
	missingDev := filepath.Join(dir, "missing-dev")
	if err := checkWritableLoopAttachmentIn(img, missingSys, missingDev); err == nil {
		t.Fatal("expected error when both sysfs and /dev enumeration fail")
	}

	// Sysfs entry has backing_file, but /dev/loop0 is missing -> must fail closed.
	sysBlock := filepath.Join(dir, "sys-block")
	emptyDev := filepath.Join(dir, "empty-dev")
	if err := os.MkdirAll(filepath.Join(sysBlock, "loop0", "loop"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sysBlock, "loop0", "loop", "backing_file"), []byte(img+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(emptyDev, 0700); err != nil {
		t.Fatal(err)
	}
	if err := checkWritableLoopAttachmentIn(img, sysBlock, emptyDev); err == nil {
		t.Fatal("expected error when sysfs backing_file exists but /dev/loop0 is missing")
	}

	// Missing /dev/loop0 backed by a different live file -> ignored.
	otherBackingImg := filepath.Join(dir, "other-backing.img")
	if err := os.WriteFile(otherBackingImg, make([]byte, 4096), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sysBlock, "loop0", "loop", "backing_file"), []byte(otherBackingImg+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := checkWritableLoopAttachmentIn(img, sysBlock, emptyDev); err != nil {
		t.Fatalf("expected unrelated loop with missing /dev/loop0 to be ignored, got: %v", err)
	}

	// Missing /dev/loop0 backed by a deleted unrelated file -> fail closed.
	if err := os.WriteFile(filepath.Join(sysBlock, "loop0", "loop", "backing_file"), []byte(otherBackingImg+" (deleted)\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := checkWritableLoopAttachmentIn(img, sysBlock, emptyDev); err == nil {
		t.Fatal("expected error when sysfs backing_file is deleted and /dev/loop0 is missing")
	}

	// Missing /dev/loop0 backed by target image but marked read-only in sysfs -> ignored.
	if err := os.WriteFile(filepath.Join(sysBlock, "loop0", "loop", "backing_file"), []byte(img+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sysBlock, "loop0", "ro"), []byte("1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := checkWritableLoopAttachmentIn(img, sysBlock, emptyDev); err != nil {
		t.Fatalf("expected read-only loop with missing /dev/loop0 to be ignored, got: %v", err)
	}

	// Missing /dev/loop0 backed by target image and writable (ro=0) -> fail closed.
	if err := os.WriteFile(filepath.Join(sysBlock, "loop0", "ro"), []byte("0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := checkWritableLoopAttachmentIn(img, sysBlock, emptyDev); err == nil {
		t.Fatal("expected error when writable loop with missing /dev/loop0 backs target image")
	}

	// Sysfs entry without backing_file represents a detached loop -> ignored.
	detachedSys := filepath.Join(dir, "detached-sys")
	if err := os.MkdirAll(filepath.Join(detachedSys, "loop0"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := checkWritableLoopAttachmentIn(img, detachedSys, emptyDev); err != nil {
		t.Fatalf("expected detached sysfs loop entry to be ignored, got: %v", err)
	}

	// When sysfs is unavailable, /dev fallback skips non-loop entries (loop-control, loop0p1).
	fallbackDev := filepath.Join(dir, "fallback-dev")
	if err := os.MkdirAll(fallbackDev, 0700); err != nil {
		t.Fatal(err)
	}
	for _, nonLoop := range []string{"loop-control", "loop0p1", "sda"} {
		if err := os.WriteFile(filepath.Join(fallbackDev, nonLoop), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := checkWritableLoopAttachmentIn(img, missingSys, fallbackDev); err != nil {
		t.Fatalf("expected /dev fallback with no loopN nodes to pass, got: %v", err)
	}

	// A regular file named loop0 fails IoctlLoopGetStatus64 with ENOTTY (not ENXIO) -> must fail closed.
	if err := os.WriteFile(filepath.Join(fallbackDev, "loop0"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := checkWritableLoopAttachmentIn(img, missingSys, fallbackDev); err == nil {
		t.Fatal("expected non-ENXIO ioctl failure in /dev fallback to return error")
	}

	// Non-root sysfs backing_file check: only a different live inode is safely ignored.
	otherImg := filepath.Join(dir, "other.img")
	if err := os.WriteFile(otherImg, make([]byte, 4096), 0600); err != nil {
		t.Fatal(err)
	}
	var st unix.Stat_t
	if err := unix.Stat(img, &st); err != nil {
		t.Fatal(err)
	}
	// Stat_t.Dev is uint32 on Linux MIPS architectures.
	targetDev := uint64(st.Dev) //nolint:unconvert
	otherBacking := filepath.Join(dir, "other-backing")
	if err := os.WriteFile(otherBacking, []byte(otherImg+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if diff, err := isLoopBackedByDifferentFile(otherBacking, targetDev, st.Ino); err != nil || !diff {
		t.Fatalf("expected different live backing file to return (true, nil), got (%v, %v)", diff, err)
	}
	sameBacking := filepath.Join(dir, "same-backing")
	if err := os.WriteFile(sameBacking, []byte(img+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if diff, err := isLoopBackedByDifferentFile(sameBacking, targetDev, st.Ino); err != nil || diff {
		t.Fatalf("expected matching backing file to return (false, nil), got (%v, %v)", diff, err)
	}
	deletedBacking := filepath.Join(dir, "deleted-backing")
	if err := os.WriteFile(deletedBacking, []byte(otherImg+" (deleted)\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if diff, err := isLoopBackedByDifferentFile(deletedBacking, targetDev, st.Ino); err != nil || diff {
		t.Fatalf("expected deleted backing file to fail closed (false, nil), got (%v, %v)", diff, err)
	}
	missingBacking := filepath.Join(dir, "missing-backing")
	if err := os.WriteFile(missingBacking, []byte(filepath.Join(dir, "nope.img")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if diff, err := isLoopBackedByDifferentFile(missingBacking, targetDev, st.Ino); err == nil || diff {
		t.Fatalf("expected missing backing file target to return error, got (%v, %v)", diff, err)
	}
}

func TestInspectLoopInfoUnknownIdentity(t *testing.T) {
	dir := t.TempDir()
	targetImg := filepath.Join(dir, "target.img")
	otherImg := filepath.Join(dir, "other.img")
	if err := os.WriteFile(targetImg, make([]byte, 4096), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(otherImg, make([]byte, 4096), 0600); err != nil {
		t.Fatal(err)
	}

	var st unix.Stat_t
	if err := unix.Stat(targetImg, &st); err != nil {
		t.Fatal(err)
	}
	// Stat_t.Dev is uint32 on Linux MIPS architectures.
	targetDev := uint64(st.Dev) //nolint:unconvert
	targetIno := st.Ino

	roFile := filepath.Join(dir, "ro")
	backingFile := filepath.Join(dir, "backing_file")

	setSysfs := func(roVal, backingVal string) {
		if err := os.WriteFile(roFile, []byte(roVal), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(backingFile, []byte(backingVal), 0600); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Unknown identity, writable, no sysfs -> fail closed.
	attached, ro, err := inspectLoopInfo("/dev/loop0", &unix.LoopInfo64{}, filepath.Join(dir, "no-ro"), filepath.Join(dir, "no-backing"), false, targetDev, targetIno)
	if !errors.Is(err, errdefs.ErrFailedPrecondition) || attached || ro {
		t.Fatalf("case 1: expected (false, false, ErrFailedPrecondition), got (%v, %v, %v)", attached, ro, err)
	}

	// 2. Unknown identity, LO_FLAGS_READ_ONLY, no sysfs -> skip as read-only.
	attached, ro, err = inspectLoopInfo("/dev/loop0", &unix.LoopInfo64{Flags: unix.LO_FLAGS_READ_ONLY}, filepath.Join(dir, "no-ro"), filepath.Join(dir, "no-backing"), false, targetDev, targetIno)
	if err != nil || attached || !ro {
		t.Fatalf("case 2: expected (false, true, nil), got (%v, %v, %v)", attached, ro, err)
	}

	// 3. Unknown identity, writable flags, sysfs ro=1 -> skip as read-only.
	setSysfs("1\n", targetImg+"\n")
	attached, ro, err = inspectLoopInfo("/dev/loop0", &unix.LoopInfo64{}, roFile, backingFile, true, targetDev, targetIno)
	if err != nil || attached || !ro {
		t.Fatalf("case 3: expected (false, true, nil), got (%v, %v, %v)", attached, ro, err)
	}

	// 4. Unknown identity, writable, sysfs backing_file points to different live file -> skip.
	setSysfs("0\n", otherImg+"\n")
	attached, ro, err = inspectLoopInfo("/dev/loop0", &unix.LoopInfo64{}, roFile, backingFile, true, targetDev, targetIno)
	if err != nil || attached || ro {
		t.Fatalf("case 4: expected (false, false, nil), got (%v, %v, %v)", attached, ro, err)
	}

	// 5. Unknown identity, writable, sysfs backing_file points to target image -> fail closed.
	setSysfs("0\n", targetImg+"\n")
	attached, ro, err = inspectLoopInfo("/dev/loop0", &unix.LoopInfo64{}, roFile, backingFile, true, targetDev, targetIno)
	if !errors.Is(err, errdefs.ErrFailedPrecondition) || attached || ro {
		t.Fatalf("case 5: expected (false, false, ErrFailedPrecondition), got (%v, %v, %v)", attached, ro, err)
	}

	// 6a. Unknown identity, writable, sysfs backing_file deleted -> fail closed.
	setSysfs("0\n", otherImg+" (deleted)\n")
	attached, ro, err = inspectLoopInfo("/dev/loop0", &unix.LoopInfo64{}, roFile, backingFile, true, targetDev, targetIno)
	if !errors.Is(err, errdefs.ErrFailedPrecondition) || attached || ro {
		t.Fatalf("case 6a: expected (false, false, ErrFailedPrecondition), got (%v, %v, %v)", attached, ro, err)
	}

	// 6b. Unknown identity, writable, sysfs backing_file missing -> fail closed.
	setSysfs("0\n", filepath.Join(dir, "missing.img")+"\n")
	attached, ro, err = inspectLoopInfo("/dev/loop0", &unix.LoopInfo64{}, roFile, backingFile, true, targetDev, targetIno)
	if !errors.Is(err, errdefs.ErrFailedPrecondition) || attached || ro {
		t.Fatalf("case 6b: expected (false, false, ErrFailedPrecondition), got (%v, %v, %v)", attached, ro, err)
	}

	// 7. Known matching writable identity -> (true, false, nil).
	setSysfs("0\n", targetImg+"\n")
	attached, ro, err = inspectLoopInfo("/dev/loop0", &unix.LoopInfo64{Device: targetDev, Inode: targetIno}, roFile, backingFile, true, targetDev, targetIno)
	if err != nil || !attached || ro {
		t.Fatalf("case 7: expected (true, false, nil), got (%v, %v, %v)", attached, ro, err)
	}

	// 8. Known non-matching identity -> (false, false, nil).
	attached, ro, err = inspectLoopInfo("/dev/loop0", &unix.LoopInfo64{Device: targetDev, Inode: targetIno + 1}, roFile, backingFile, true, targetDev, targetIno)
	if err != nil || attached || ro {
		t.Fatalf("case 8: expected (false, false, nil), got (%v, %v, %v)", attached, ro, err)
	}
}
