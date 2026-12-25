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
	"archive/tar"
	"context"
	"fmt"
	"io"
	"io/fs"
	"path"
	"slices"
	"strings"
)

const (
	whiteoutPrefix = ".wh."
	opaqueWhiteout = ".wh..wh..opq"
	paxXattrPrefix = "SCHILY.xattr."
)

// overlayXattrPrefixes are the xattr namespaces overlayfs reserves for its own
// metadata. A layer image carries them to mark whiteouts and opaque
// directories; they are not file content.
var overlayXattrPrefixes = []string{"trusted.overlay.", "user.overlay."}

// WriteTar writes the content of an EROFS layer image, opened as fsys with
// go-erofs, to w as an OCI layer tar stream.
//
// Overlayfs whiteouts in the image (character devices 0:0, and zero-size
// regular files with "trusted.overlay.whiteout" or "user.overlay.whiteout" in
// directories whose "overlay.opaque" xattr is "x") are written as
// ".wh.<name>" entries, and directories marked opaque with
// "trusted.overlay.opaque" or "user.overlay.opaque" are followed by a
// ".wh..wh..opq" entry. Other overlayfs xattrs are dropped.
//
// The tar stream does not include the root directory, except for its
// ".wh..wh..opq" entry if it is opaque.
func WriteTar(ctx context.Context, fsys fs.FS, w io.Writer) error {
	tw := tar.NewWriter(w)
	// inode numbers of the files already written, to write the later
	// names of a hard-linked file as links to the first one.
	links := make(map[uint64]string)
	// directories marked with the "overlay.opaque" xattr set to "x", in which
	// regular files may be whiteouts.
	xwhiteoutDirs := make(map[string]struct{})
	err := fs.WalkDir(fsys, ".", func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		fi, err := fs.Lstat(fsys, p)
		if err != nil {
			return err
		}
		if v, ok := overlayXattr(fi, "opaque"); ok && v == "x" && fi.IsDir() {
			xwhiteoutDirs[p] = struct{}{}
		}
		if p == "." {
			// Only keep the opaque marker of the root directory, which a
			// ".wh..wh..opq" entry at the top of the layer sets.
			if isOpaqueDir(fi) {
				return writeOpaqueWhiteout(tw, p, fi)
			}
			return nil
		}
		_, xwhiteoutDir := xwhiteoutDirs[path.Dir(p)]
		return writeTarEntry(tw, fsys, p, fi, xwhiteoutDir, links)
	})
	if err != nil {
		return fmt.Errorf("failed to convert EROFS to tar: %w", err)
	}
	return tw.Close()
}

// writeTarEntry writes the entry of the file p. xwhiteoutDir is whether its
// directory is marked to hold whiteouts that are regular files.
func writeTarEntry(tw *tar.Writer, fsys fs.FS, p string, fi fs.FileInfo, xwhiteoutDir bool, links map[uint64]string) error {
	mode := fi.Mode()
	rdev := rdevOf(fi)
	// A tar layer would take a file with this name for a whiteout, and the
	// whiteout of such a file, such as ".wh..wh..opq", for another one.
	if strings.HasPrefix(path.Base(p), whiteoutPrefix) {
		return fmt.Errorf("file with the whiteout prefix %q cannot be converted to a tar entry: %s", whiteoutPrefix, p)
	}
	if isWhiteout(fi, xwhiteoutDir) {
		dir, base := path.Split(p)
		return tw.WriteHeader(&tar.Header{
			Typeflag: tar.TypeReg,
			Name:     dir + whiteoutPrefix + base,
			Mode:     0o600,
			ModTime:  fi.ModTime(),
			Format:   tar.FormatPAX,
		})
	}

	hdr := &tar.Header{
		Name:    p,
		Mode:    int64(mode.Perm()),
		ModTime: fi.ModTime(),
		Format:  tar.FormatPAX,
	}
	if mode&fs.ModeSetuid != 0 {
		hdr.Mode |= 0o4000
	}
	if mode&fs.ModeSetgid != 0 {
		hdr.Mode |= 0o2000
	}
	if mode&fs.ModeSticky != 0 {
		hdr.Mode |= 0o1000
	}
	if o, ok := fi.(interface {
		UID() uint32
		GID() uint32
	}); ok {
		hdr.Uid = int(o.UID())
		hdr.Gid = int(o.GID())
	}

	if x, ok := fi.(interface{ GetAllXattr() map[string]string }); ok {
		for name, value := range x.GetAllXattr() {
			if isOverlayXattr(name) {
				continue
			}
			if hdr.PAXRecords == nil {
				hdr.PAXRecords = make(map[string]string)
			}
			hdr.PAXRecords[paxXattrPrefix+name] = value
		}
	}

	// Write the later names of a hard-linked file as links to the first
	// one, for any type of file but directories, as the tar writer of
	// pkg/archive does. Sockets are not written at all.
	if !mode.IsDir() && mode&fs.ModeSocket == 0 {
		if o, ok := fi.(interface {
			Ino() uint64
			Nlink() uint64
		}); ok && o.Nlink() > 1 {
			if target, ok := links[o.Ino()]; ok {
				hdr.Typeflag = tar.TypeLink
				hdr.Linkname = target
				return tw.WriteHeader(hdr)
			}
			links[o.Ino()] = p
		}
	}

	switch {
	case mode.IsDir():
		hdr.Typeflag = tar.TypeDir
		hdr.Name += "/"
	case mode.IsRegular():
		hdr.Typeflag = tar.TypeReg
		hdr.Size = fi.Size()
	case mode&fs.ModeSymlink != 0:
		target, err := fs.ReadLink(fsys, p)
		if err != nil {
			return err
		}
		hdr.Typeflag = tar.TypeSymlink
		hdr.Linkname = target
	case mode&fs.ModeDevice != 0:
		if mode&fs.ModeCharDevice != 0 {
			hdr.Typeflag = tar.TypeChar
		} else {
			hdr.Typeflag = tar.TypeBlock
		}
		hdr.Devmajor, hdr.Devminor = decodeDev(rdev)
	case mode&fs.ModeNamedPipe != 0:
		hdr.Typeflag = tar.TypeFifo
	case mode&fs.ModeSocket != 0:
		// Sockets cannot be stored in a tar stream.
		return nil
	default:
		return fmt.Errorf("unsupported file type %v: %s", mode.Type(), p)
	}

	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}

	switch hdr.Typeflag {
	case tar.TypeReg:
		if hdr.Size > 0 {
			f, err := fsys.Open(p)
			if err != nil {
				return err
			}
			n, err := io.Copy(tw, f)
			f.Close()
			if err != nil {
				return fmt.Errorf("failed to copy %s: %w", p, err)
			}
			if n != hdr.Size {
				return fmt.Errorf("failed to copy %s: size changed from %d to %d", p, hdr.Size, n)
			}
		}
	case tar.TypeDir:
		if isOpaqueDir(fi) {
			return writeOpaqueWhiteout(tw, p, fi)
		}
	}
	return nil
}

// isWhiteout reports whether fi is an overlayfs whiteout: a character device
// 0:0, or, in a directory marked with the "overlay.opaque" xattr set to "x",
// a zero-size regular file with the "overlay.whiteout" xattr.
func isWhiteout(fi fs.FileInfo, xwhiteoutDir bool) bool {
	mode := fi.Mode()
	if mode&fs.ModeCharDevice != 0 && rdevOf(fi) == 0 {
		return true
	}
	if xwhiteoutDir && mode.IsRegular() && fi.Size() == 0 {
		_, ok := overlayXattr(fi, "whiteout")
		return ok
	}
	return false
}

// isOpaqueDir reports whether fi is a directory marked opaque with
// "trusted.overlay.opaque" or "user.overlay.opaque".
func isOpaqueDir(fi fs.FileInfo) bool {
	v, ok := overlayXattr(fi, "opaque")
	return ok && v == "y" && fi.IsDir()
}

// overlayXattr returns the value of the overlayfs xattr "trusted.overlay.<key>"
// or "user.overlay.<key>" of fi.
func overlayXattr(fi fs.FileInfo, key string) (string, bool) {
	x, ok := fi.(interface{ GetAllXattr() map[string]string })
	if !ok {
		return "", false
	}
	xattrs := x.GetAllXattr()
	for _, prefix := range overlayXattrPrefixes {
		if v, ok := xattrs[prefix+key]; ok {
			return v, true
		}
	}
	return "", false
}

// writeOpaqueWhiteout writes the ".wh..wh..opq" entry of the opaque directory
// dir.
func writeOpaqueWhiteout(tw *tar.Writer, dir string, fi fs.FileInfo) error {
	return tw.WriteHeader(&tar.Header{
		Typeflag: tar.TypeReg,
		Name:     path.Join(dir, opaqueWhiteout),
		Mode:     0o600,
		ModTime:  fi.ModTime(),
		Format:   tar.FormatPAX,
	})
}

func isOverlayXattr(name string) bool {
	return slices.ContainsFunc(overlayXattrPrefixes, func(prefix string) bool {
		return strings.HasPrefix(name, prefix)
	})
}

func rdevOf(fi fs.FileInfo) uint64 {
	if d, ok := fi.(interface{ Rdev() uint64 }); ok {
		return d.Rdev()
	}
	return 0
}

// decodeDev splits a device number in the Linux kernel's new_encode_dev
// format, which EROFS stores on disk, into its major and minor numbers.
func decodeDev(dev uint64) (major, minor int64) {
	major = int64((dev & 0xfff00) >> 8)
	minor = int64((dev & 0xff) | ((dev >> 12) & 0xfff00))
	return major, minor
}
