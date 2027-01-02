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
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/containerd/errdefs"
)

func writeFakeExt4Image(t *testing.T, path string, incompat uint32) {
	t.Helper()
	buf := make([]byte, ext4SuperblockOffset+ext4SuperblockReadSize)
	binary.LittleEndian.PutUint16(buf[ext4SuperblockOffset+ext4MagicOffset:], ext4SuperMagic)
	binary.LittleEndian.PutUint32(buf[ext4SuperblockOffset+ext4FeatureIncompatOffset:], incompat)
	if err := os.WriteFile(path, buf, 0600); err != nil {
		t.Fatalf("failed to write fake ext4 image: %v", err)
	}
}

func updateFakeExt4Incompat(path string, incompat uint32) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	var buf [4]byte
	binary.LittleEndian.PutUint32(buf[:], incompat)
	_, err = f.WriteAt(buf[:], ext4SuperblockOffset+ext4FeatureIncompatOffset)
	return err
}

func setFakeExt4Incompat(t *testing.T, path string, incompat uint32) {
	t.Helper()
	if err := updateFakeExt4Incompat(path, incompat); err != nil {
		t.Fatalf("failed to update fake ext4 image: %v", err)
	}
}

func stubLoopAttachmentCheck(t *testing.T) {
	t.Helper()
	orig := checkLoopAttachment
	checkLoopAttachment = func(string) error { return nil }
	t.Cleanup(func() { checkLoopAttachment = orig })
}

func TestCheckExt4Clean(t *testing.T) {
	stubLoopAttachmentCheck(t)
	dir := t.TempDir()

	cleanPath := filepath.Join(dir, "clean.img")
	writeFakeExt4Image(t, cleanPath, 0x2c2)
	if err := ensureBlockFileClean(cleanPath); err != nil {
		t.Fatalf("expected clean ext4 image to pass, got: %v", err)
	}

	dirtyPath := filepath.Join(dir, "dirty.img")
	writeFakeExt4Image(t, dirtyPath, 0x2c2|ext4FeatureIncompatRecover)
	if err := ensureBlockFileClean(dirtyPath); !errors.Is(err, errdefs.ErrFailedPrecondition) {
		t.Fatalf("expected ErrFailedPrecondition for dirty ext4 image, got: %v", err)
	}

	nonExt4Path := filepath.Join(dir, "other.img")
	if err := os.WriteFile(nonExt4Path, make([]byte, 4096), 0600); err != nil {
		t.Fatal(err)
	}
	if err := ensureBlockFileClean(nonExt4Path); err != nil {
		t.Fatalf("expected non-ext4 image to pass, got: %v", err)
	}

	shortPath := filepath.Join(dir, "short.img")
	if err := os.WriteFile(shortPath, []byte("short"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := ensureBlockFileClean(shortPath); err != nil {
		t.Fatalf("expected short file to pass, got: %v", err)
	}

	missingPath := filepath.Join(dir, "missing.img")
	if err := ensureBlockFileClean(missingPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected ErrNotExist for missing file, got: %v", err)
	}
}

func TestWaitForBlockFileClean(t *testing.T) {
	stubLoopAttachmentCheck(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "transient.img")
	writeFakeExt4Image(t, path, 0x2c2|ext4FeatureIncompatRecover)

	// Clears asynchronously while waiting -> should succeed.
	// Update in place (no truncation) and join the updater before reusing path.
	errCh := make(chan error, 1)
	go func() {
		time.Sleep(25 * time.Millisecond)
		errCh <- updateFakeExt4Incompat(path, 0x2c2)
	}()
	waitErr := waitForBlockFileClean(context.Background(), path, 500*time.Millisecond)
	if updateErr := <-errCh; updateErr != nil {
		t.Fatalf("failed to update fake ext4 image: %v", updateErr)
	}
	if waitErr != nil {
		t.Fatalf("expected waitForBlockFileClean to succeed once clean, got: %v", waitErr)
	}

	// Stays dirty until timeout -> ErrFailedPrecondition.
	setFakeExt4Incompat(t, path, 0x2c2|ext4FeatureIncompatRecover)
	if err := waitForBlockFileClean(context.Background(), path, 40*time.Millisecond); !errors.Is(err, errdefs.ErrFailedPrecondition) {
		t.Fatalf("expected ErrFailedPrecondition on timeout, got: %v", err)
	}

	// Cancelled context -> returns context.Canceled wrapping ErrFailedPrecondition.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		time.Sleep(15 * time.Millisecond)
		cancel()
	}()
	err := waitForBlockFileClean(ctx, path, 500*time.Millisecond)
	<-done
	if !errors.Is(err, context.Canceled) || !errors.Is(err, errdefs.ErrFailedPrecondition) {
		t.Fatalf("expected Canceled + ErrFailedPrecondition, got: %v", err)
	}
}

func TestSnapshotterRejectsDirtyExt4OnCommitAndPrepare(t *testing.T) {
	stubLoopAttachmentCheck(t)
	ctx := context.Background()
	dir := t.TempDir()

	scratch := filepath.Join(dir, "scratch")
	writeFakeExt4Image(t, scratch, 0x2c2)

	snIface, err := NewSnapshotter(filepath.Join(dir, "root"), WithScratchFile(scratch), WithFSType("ext4"))
	if err != nil {
		t.Fatalf("NewSnapshotter failed: %v", err)
	}
	defer snIface.Close()
	sn := snIface.(*snapshotter)
	sn.unmountWaitTimeout = 30 * time.Millisecond

	mounts, err := sn.Prepare(ctx, "active-1", "")
	if err != nil {
		t.Fatalf("Prepare active-1 failed: %v", err)
	}
	blockPath := mounts[0].Source

	// Mark active snapshot ext4 superblock as needing recovery.
	writeFakeExt4Image(t, blockPath, 0x2c2|ext4FeatureIncompatRecover)

	if err := sn.Commit(ctx, "committed-1", "active-1"); !errors.Is(err, errdefs.ErrFailedPrecondition) {
		t.Fatalf("expected Commit to fail with ErrFailedPrecondition on dirty ext4, got: %v", err)
	}

	// Mark clean and commit.
	writeFakeExt4Image(t, blockPath, 0x2c2)
	if err := sn.Commit(ctx, "committed-1", "active-1"); err != nil {
		t.Fatalf("expected Commit to succeed on clean ext4, got: %v", err)
	}

	// Mark committed parent dirty and verify child Prepare refuses to copy it.
	writeFakeExt4Image(t, blockPath, 0x2c2|ext4FeatureIncompatRecover)
	if _, err := sn.Prepare(ctx, "active-2", "committed-1"); !errors.Is(err, errdefs.ErrFailedPrecondition) {
		t.Fatalf("expected Prepare to fail with ErrFailedPrecondition when parent is dirty, got: %v", err)
	}

	// Mark clean again and verify child Prepare succeeds.
	writeFakeExt4Image(t, blockPath, 0x2c2)
	if _, err := sn.Prepare(ctx, "active-2", "committed-1"); err != nil {
		t.Fatalf("expected Prepare to succeed when parent is clean, got: %v", err)
	}
}
