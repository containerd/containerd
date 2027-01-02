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
	"time"

	"github.com/containerd/errdefs"
)

const (
	// ext2/ext3/ext4 primary superblock starts at byte offset 1024.
	ext4SuperblockOffset       = 1024
	ext4SuperblockReadSize     = 100 // covers s_magic (0x38) through s_feature_incompat (0x60..0x64)
	ext4MagicOffset            = 0x38
	ext4FeatureIncompatOffset  = 0x60
	ext4SuperMagic             = 0xEF53
	ext4FeatureIncompatRecover = 0x0004

	defaultUnmountWaitTimeout = 2 * time.Second
	unmountPollInitial        = 10 * time.Millisecond
	unmountPollMax            = 100 * time.Millisecond
)

// waitForBlockFileClean waits up to timeout for a block file to be detached
// from any writable loop device and have a clean ext4 superblock. Waiting
// briefly accommodates asynchronous kernel autoclear teardown right after
// umount without masking a leaked writable mount.
func waitForBlockFileClean(ctx context.Context, path string, timeout time.Duration) error {
	err := ensureBlockFileClean(path)
	if err == nil || !errors.Is(err, errdefs.ErrFailedPrecondition) || timeout <= 0 {
		return err
	}

	deadline := time.NewTimer(timeout)
	defer deadline.Stop()

	delay := unmountPollInitial
	for {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("%w: %w", ctx.Err(), err)
		case <-deadline.C:
			timer.Stop()
			return err
		case <-timer.C:
		}

		err = ensureBlockFileClean(path)
		if err == nil || !errors.Is(err, errdefs.ErrFailedPrecondition) {
			return err
		}
		if delay < unmountPollMax {
			delay *= 2
			if delay > unmountPollMax {
				delay = unmountPollMax
			}
		}
	}
}

var checkLoopAttachment = checkWritableLoopAttachment

// ensureBlockFileClean verifies that a block file is not actively attached to a
// writable loop device and does not have an unclean ext4 superblock requiring
// journal recovery before committing or copying it into a child snapshot.
func ensureBlockFileClean(path string) error {
	if err := checkLoopAttachment(path); err != nil {
		return err
	}
	return checkExt4Clean(path)
}

func checkExt4Clean(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("failed to open block file %s: %w", path, err)
	}
	defer f.Close()

	var sb [ext4SuperblockReadSize]byte
	if _, err := f.ReadAt(sb[:], ext4SuperblockOffset); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return nil
		}
		return fmt.Errorf("failed to read superblock of %s: %w", path, err)
	}

	if binary.LittleEndian.Uint16(sb[ext4MagicOffset:ext4MagicOffset+2]) != ext4SuperMagic {
		return nil
	}

	incompat := binary.LittleEndian.Uint32(sb[ext4FeatureIncompatOffset : ext4FeatureIncompatOffset+4])
	if incompat&ext4FeatureIncompatRecover != 0 {
		return fmt.Errorf("block file %s ext4 filesystem needs recovery (still mounted or uncleanly unmounted): %w", path, errdefs.ErrFailedPrecondition)
	}
	return nil
}
