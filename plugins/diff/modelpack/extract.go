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

package modelpack

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/containerd/log"
	modelspec "github.com/modelpack/model-spec/specs-go/v1"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/containerd/containerd/v2/pkg/archive"
)

// extractTar extracts a tar layer into dir with the tar extraction used for
// container image layers, restricted to what a ModelPack layer may contain:
// only regular files and directories are created, links are skipped and any
// other entry type fails the layer. Ownership, setuid, setgid and sticky bits
// of the archive are not applied, and there are no whiteouts.
func extractTar(ctx context.Context, dir string, r io.Reader) error {
	_, err := archive.Apply(ctx, dir, r,
		archive.WithNoSameOwner(),
		archive.WithConvertWhiteout(func(*tar.Header, string) (bool, error) {
			return true, nil
		}),
		// The name was cleaned before the filter is called.
		archive.WithFilter(func(hdr *tar.Header) (bool, error) {
			if !filepath.IsLocal(hdr.Name) {
				return false, fmt.Errorf("unsafe path %q in ModelPack layer: %w", hdr.Name, errdefs.ErrInvalidArgument)
			}
			switch hdr.Typeflag {
			case tar.TypeReg, tar.TypeDir:
			case tar.TypeXGlobalHeader:
				return false, nil
			case tar.TypeSymlink, tar.TypeLink:
				log.G(ctx).Warnf("link %q ignored: not supported in ModelPack layers", hdr.Name)
				return false, nil
			default:
				return false, fmt.Errorf("unsupported entry type %q for %q in ModelPack layer: %w", hdr.Typeflag, hdr.Name, errdefs.ErrInvalidArgument)
			}
			// Special permission bits and extended attributes are not applied.
			hdr.Mode &= int64(os.ModePerm)
			hdr.PAXRecords = nil
			return true, nil
		}),
	)
	return err
}

// file is the regular file a raw layer is extracted to.
type file struct {
	name    string
	perm    os.FileMode
	modTime time.Time
}

// rawFile resolves the file of a raw layer from its annotations. The path
// comes from org.cncf.model.filepath, falling back to
// org.opencontainers.image.title.
func rawFile(annotations map[string]string) (file, error) {
	name := annotations[modelspec.AnnotationFilepath]
	if name == "" {
		name = annotations[ocispec.AnnotationTitle]
	}
	if name == "" {
		return file{}, fmt.Errorf("missing %q or %q annotation for ModelPack raw layer: %w",
			modelspec.AnnotationFilepath, ocispec.AnnotationTitle, errdefs.ErrInvalidArgument)
	}
	if strings.HasPrefix(name, "/") || strings.HasSuffix(name, "/") || strings.ContainsRune(name, 0) {
		return file{}, fmt.Errorf("unsafe ModelPack raw layer path %q: %w", name, errdefs.ErrInvalidArgument)
	}
	rel := strings.TrimPrefix(name, "./")
	for seg := range strings.SplitSeq(rel, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return file{}, fmt.Errorf("unsafe ModelPack raw layer path %q: %w", name, errdefs.ErrInvalidArgument)
		}
		if runtime.GOOS == "windows" && strings.ContainsAny(seg, `\:`) {
			return file{}, fmt.Errorf("invalid Windows path character in ModelPack raw layer path %q: %w", name, errdefs.ErrInvalidArgument)
		}
	}

	// A regular non-executable file unless a mode is recorded. Setuid,
	// setgid and sticky bits are dropped, ownership is not applied.
	f := file{name: rel, perm: 0o644}
	if raw := annotations[modelspec.AnnotationFileMetadata]; raw != "" {
		var meta modelspec.FileMetadata
		if err := json.Unmarshal([]byte(raw), &meta); err != nil {
			return file{}, fmt.Errorf("invalid %q annotation: %w", modelspec.AnnotationFileMetadata, err)
		}
		if meta.Mode != 0 {
			f.perm = os.FileMode(meta.Mode) & os.ModePerm
		}
		f.modTime = meta.ModTime
	}
	return f, nil
}

// extractRaw writes a raw layer as the file f in dir. Links are not followed
// and the permissions are subject to the umask of the process.
func extractRaw(ctx context.Context, dir string, f file, r io.Reader) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()

	parent := ""
	for seg := range strings.SplitSeq(path.Dir(f.name), "/") {
		parent = path.Join(parent, seg)
		info, err := root.Lstat(parent)
		if errors.Is(err, fs.ErrNotExist) {
			err = root.Mkdir(parent, 0o755)
		} else if err == nil && !info.IsDir() {
			err = fmt.Errorf("%q in ModelPack layer is not a directory: %w", parent, errdefs.ErrInvalidArgument)
		}
		if err != nil {
			return err
		}
	}

	if info, err := root.Lstat(f.name); err == nil {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("cannot write ModelPack raw layer over %q: %w", f.name, errdefs.ErrInvalidArgument)
		}
		if err := root.Remove(f.name); err != nil {
			return err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	w, err := root.OpenFile(f.name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, f.perm)
	if err != nil {
		return err
	}
	_, err = io.Copy(w, &contextReader{ctx: ctx, r: r})
	if cerr := w.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = root.Remove(f.name)
		return err
	}
	if !f.modTime.IsZero() {
		_ = root.Chtimes(f.name, f.modTime, f.modTime)
	}
	return nil
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (cr *contextReader) Read(p []byte) (int, error) {
	if err := cr.ctx.Err(); err != nil {
		return 0, err
	}
	return cr.r.Read(p)
}
