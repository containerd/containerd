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
	"fmt"
	"io"
	"os"
	"runtime"
	"time"

	"github.com/containerd/continuity/fs"
	"github.com/containerd/errdefs"
)

const (
	defaultParentReadyTimeout      = 5 * time.Second
	defaultParentReadyPollInterval = 50 * time.Millisecond

	// ext2/ext3/ext4 superblock layout offsets (see Linux fs/ext4/ext4.h).
	ext4SuperblockOffset       = 1024
	ext4SuperblockMinReadSize  = 0x64
	ext4SuperMagicOffset       = 0x38
	ext4SuperMagic             = 0xEF53
	ext4FeatureIncompatOffset  = 0x60
	ext4FeatureIncompatRecover = 0x0004
)

func (o *snapshotter) waitForCleanParentBlockFile(ctx context.Context, path string) error {
	err, retryable := checkCleanParentBlockFile(path, o.fsType)
	if err == nil || !retryable {
		return err
	}

	timeout := o.parentReadyTimeout
	if timeout <= 0 {
		timeout = defaultParentReadyTimeout
	}
	poll := o.parentReadyPollInterval
	if poll <= 0 {
		poll = defaultParentReadyPollInterval
	}

	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(poll)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: %w", err, ctx.Err())
		case <-deadline.C:
			finalErr, _ := checkCleanParentBlockFile(path, o.fsType)
			return finalErr
		case <-ticker.C:
			err, retryable = checkCleanParentBlockFile(path, o.fsType)
			if err == nil || !retryable {
				return err
			}
		}
	}
}

func checkCleanParentBlockFile(path, fsType string) (err error, retryable bool) {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("failed to open parent block file %s: %w", path, err), false
	}
	defer f.Close()

	leaseSupported, err := acquireReadLease(f)
	if err != nil {
		return fmt.Errorf("parent block file %s is still open for writing: %w", path, err), errors.Is(err, errdefs.ErrUnavailable)
	}
	if leaseSupported {
		defer releaseReadLease(f)
	}

	if isExtJournalFS(fsType) {
		needsRecovery, err := ext4NeedsRecovery(f)
		if err != nil {
			return fmt.Errorf("failed to inspect ext4 superblock for %s: %w", path, err), false
		}
		if needsRecovery {
			// When file leases are supported and succeeded above, no writer has
			// the backing file open, so the needs-recovery bit cannot clear on
			// its own. When leases are unavailable, an unmount may still be
			// flushing asynchronously.
			return fmt.Errorf("parent block file %s needs journal recovery: %w", path, errdefs.ErrFailedPrecondition), !leaseSupported
		}
	}

	return nil, false
}

func (o *snapshotter) copyCleanParentBlockFile(target, source string) error {
	src, err := os.Open(source)
	if err != nil {
		return fmt.Errorf("parent snapshot is not ready to copy: failed to open parent block file %s: %w", source, err)
	}
	defer src.Close()

	leaseSupported, err := acquireReadLease(src)
	if err != nil {
		return fmt.Errorf("parent block file %s is still open for writing: %w", source, err)
	}
	if leaseSupported {
		defer releaseReadLease(src)
	}

	if isExtJournalFS(o.fsType) {
		needsRecovery, err := ext4NeedsRecovery(src)
		if err != nil {
			return fmt.Errorf("failed to inspect ext4 superblock for %s: %w", source, err)
		}
		if needsRecovery {
			return fmt.Errorf("parent block file %s needs journal recovery: %w", source, errdefs.ErrFailedPrecondition)
		}
	}

	if o.testBeforeParentCopyHook != nil {
		if err := o.testBeforeParentCopyHook(source); err != nil {
			return err
		}
	}

	if runtime.GOOS == "darwin" {
		if err := src.Close(); err != nil {
			return fmt.Errorf("failed to close parent block file %s: %w", source, err)
		}
		return fs.CopyFile(target, source)
	}

	if err := copyFileFromReaderWithSync(target, src); err != nil {
		_ = os.Remove(target)
		return err
	}

	if leaseSupported {
		if err := checkReadLeaseIntact(src); err != nil {
			_ = os.Remove(target)
			return err
		}
	}

	return nil
}

func isExtJournalFS(fsType string) bool {
	return fsType == "ext4" || fsType == "ext3"
}

// ext4NeedsRecovery checks whether f contains an ext3/ext4 superblock with the
// EXT4_FEATURE_INCOMPAT_RECOVER (needs_recovery) bit set.
func ext4NeedsRecovery(f *os.File) (bool, error) {
	var buf [ext4SuperblockMinReadSize]byte
	n, err := f.ReadAt(buf[:], ext4SuperblockOffset)
	if err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			if n < ext4SuperblockMinReadSize {
				return false, nil
			}
		} else {
			return false, err
		}
	}

	if binary.LittleEndian.Uint16(buf[ext4SuperMagicOffset:ext4SuperMagicOffset+2]) != ext4SuperMagic {
		return false, nil
	}

	incompat := binary.LittleEndian.Uint32(buf[ext4FeatureIncompatOffset : ext4FeatureIncompatOffset+4])
	return incompat&ext4FeatureIncompatRecover != 0, nil
}
