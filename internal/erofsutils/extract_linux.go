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

package erofsutils

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/containerd/continuity/sysx"
	"github.com/containerd/log"
	"golang.org/x/sys/unix"
)

// FsckExtract extracts the files of the EROFS image at image into dir, which
// must not exist, with fsck.erofs from erofs-utils. Unlike go-erofs,
// fsck.erofs reads compressed images.
//
// Ownership, permissions, times and xattrs are preserved. The extraction
// fails if any of them cannot be, for example when setting a trusted.* xattr
// or creating a device node in a user namespace.
//
// It also fails if the image has a directory with a default ACL: fsck.erofs
// sets it before extracting the files of the directory, which then inherit
// ACLs that are not in the image.
func FsckExtract(ctx context.Context, image, dir string) error {
	cmd := exec.CommandContext(ctx, "fsck.erofs", "--extract="+dir, "--xattrs", "--preserve", image)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("fsck.erofs failed to extract %s: %s: %w", image, out, err)
	}
	// fsck.erofs only warns when it fails to set these.
	for _, w := range []string{"failed to set times", "failed to change ownership", "failed to set permissions", "ignored xattr"} {
		if bytes.Contains(out, []byte(w)) {
			return fmt.Errorf("fsck.erofs failed to preserve the attributes of the files of %s: %s", image, out)
		}
	}
	log.G(ctx).Debugf("running %s %v: %s", cmd.Path, cmd.Args, out)
	return filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return err
		}
		if _, err := unix.Lgetxattr(p, "system.posix_acl_default", nil); err == nil {
			return fmt.Errorf("%s has a default ACL, which fsck.erofs may apply to files that do not have it in %s", p, image)
		}
		return nil
	})
}

// DirFS returns a file system of the directory tree at root, for [WriteTar].
// Its [fs.FileInfo] values give the ownership, inode, device number and
// xattrs of the files, as the ones of go-erofs do.
func DirFS(root string) fs.FS {
	return statDirFS{FS: os.DirFS(root), root: root}
}

type statDirFS struct {
	fs.FS
	root string
}

func (d statDirFS) path(op, name string) (string, error) {
	if !fs.ValidPath(name) {
		return "", &fs.PathError{Op: op, Path: name, Err: fs.ErrInvalid}
	}
	return filepath.Join(d.root, filepath.FromSlash(name)), nil
}

func (d statDirFS) ReadLink(name string) (string, error) {
	p, err := d.path("readlink", name)
	if err != nil {
		return "", err
	}
	return os.Readlink(p)
}

func (d statDirFS) Lstat(name string) (fs.FileInfo, error) {
	p, err := d.path("lstat", name)
	if err != nil {
		return nil, err
	}
	fi, err := os.Lstat(p)
	if err != nil {
		return nil, err
	}
	// statx, unlike stat, has fields of the same types on every
	// architecture.
	var st unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, p, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_BASIC_STATS, &st); err != nil {
		return nil, &fs.PathError{Op: "statx", Path: p, Err: err}
	}
	names, err := sysx.LListxattr(p)
	if err != nil {
		return nil, fmt.Errorf("failed to list xattrs of %s: %w", p, err)
	}
	var xattrs map[string]string
	for _, n := range names {
		v, err := sysx.LGetxattr(p, n)
		if err != nil {
			return nil, fmt.Errorf("failed to get xattr %s of %s: %w", n, p, err)
		}
		if xattrs == nil {
			xattrs = make(map[string]string, len(names))
		}
		xattrs[n] = string(v)
	}
	return statFileInfo{FileInfo: fi, st: st, xattrs: xattrs}, nil
}

type statFileInfo struct {
	fs.FileInfo
	st     unix.Statx_t
	xattrs map[string]string
}

func (fi statFileInfo) UID() uint32                    { return fi.st.Uid }
func (fi statFileInfo) GID() uint32                    { return fi.st.Gid }
func (fi statFileInfo) Ino() uint64                    { return fi.st.Ino }
func (fi statFileInfo) Nlink() uint64                  { return uint64(fi.st.Nlink) }
func (fi statFileInfo) GetAllXattr() map[string]string { return fi.xattrs }

// Rdev returns the device number in the format EROFS stores, as go-erofs
// does. See [decodeDev].
func (fi statFileInfo) Rdev() uint64 {
	major, minor := uint64(fi.st.Rdev_major), uint64(fi.st.Rdev_minor)
	return (minor & 0xff) | (major << 8) | ((minor &^ 0xff) << 12)
}
