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

package apply

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/containerd/log"
	"golang.org/x/sys/unix"

	"github.com/containerd/containerd/v2/internal/erofsutils"
)

// fsckErofs extracts an EROFS image that go-erofs cannot read, such as a
// compressed one, with fsck.erofs to a temporary directory, and returns the
// file system of that directory. openErr is the error of go-erofs.
//
// The returned cleanup function removes the directory.
func fsckErofs(ctx context.Context, image io.ReaderAt, size int64, openErr error) (_ fs.FS, _ func(), retErr error) {
	if _, err := exec.LookPath("fsck.erofs"); err != nil {
		return nil, nil, fmt.Errorf("%w (fsck.erofs from erofs-utils is needed to apply this layer: %w)", openErr, err)
	}
	log.G(ctx).WithError(openErr).Debug("falling back to fsck.erofs to extract the erofs layer")

	tmp, err := os.MkdirTemp("", "containerd-erofs-fsck-")
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() {
		if err := os.RemoveAll(tmp); err != nil {
			log.G(ctx).WithError(err).WithField("dir", tmp).Warn("failed to remove the erofs extraction directory")
		}
	}
	defer func() {
		if retErr != nil {
			cleanup()
		}
	}()
	// The extracted files must only get the ACLs in the image, not the ones
	// they would inherit from a default ACL of the temporary directory.
	if err := unix.Removexattr(tmp, "system.posix_acl_default"); err != nil &&
		!errors.Is(err, unix.ENODATA) && !errors.Is(err, unix.EOPNOTSUPP) {
		return nil, nil, fmt.Errorf("failed to remove the default ACL of %s: %w", tmp, err)
	}

	f, ok := image.(*os.File)
	if !ok {
		// fsck.erofs needs the image as a file.
		if f, err = os.Create(filepath.Join(tmp, "layer.erofs")); err != nil {
			return nil, nil, err
		}
		_, err = io.Copy(f, ctxReader{ctx, io.NewSectionReader(image, 0, size)})
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return nil, nil, fmt.Errorf("failed to copy the erofs layer: %w", err)
		}
	}
	root := filepath.Join(tmp, "rootfs")
	if err := erofsutils.FsckExtract(ctx, f.Name(), root); err != nil {
		return nil, nil, errors.Join(openErr, err)
	}
	return erofsutils.DirFS(root), cleanup, nil
}
