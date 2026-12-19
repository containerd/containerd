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
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
	"time"

	goerofs "github.com/erofs/go-erofs"
	digest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/diff"
	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/internal/erofsutils"
	"github.com/containerd/errdefs"
)

// applyErofs applies a native EROFS layer onto the mounts by reading the
// files of the EROFS image with go-erofs, without mounting the image.
//
// On Linux, an image that go-erofs cannot read, such as a compressed one, is
// extracted with fsck.erofs instead.
//
// The returned descriptor has the EROFS media type without the compression
// suffix, as the EROFS differ returns for the same layer: the digest of an
// uncompressed layer is kept, and the canonical digest of the decompressed
// image is computed for a compressed one.
func (s *fsApplier) applyErofs(ctx context.Context, desc ocispec.Descriptor, mounts []mount.Mount, config diff.ApplyConfig, t1 time.Time) (ocispec.Descriptor, error) {
	mediaType, ext, compressed := strings.Cut(desc.MediaType, "+")
	if compressed && ext != "zstd" {
		return emptyDesc, fmt.Errorf("unsupported erofs layer suffix: %s", ext)
	}

	ra, err := s.store.ReaderAt(ctx, desc)
	if err != nil {
		return emptyDesc, fmt.Errorf("failed to get reader from content store: %w", err)
	}
	defer ra.Close()

	// go-erofs reads the image in random order, so only the start and the
	// successful end of the apply are reported.
	if config.Progress != nil {
		config.Progress(0)
	}

	var (
		image io.ReaderAt
		d     = ocispec.Descriptor{
			MediaType: mediaType,
			Size:      ra.Size(),
			Digest:    desc.Digest,
		}
	)
	if compressed {
		// go-erofs needs random access to the image: decompress it to a
		// temporary file first.
		f, err := os.CreateTemp("", "containerd-erofs-apply-*.erofs")
		if err != nil {
			return emptyDesc, err
		}
		defer func() {
			f.Close()
			os.Remove(f.Name())
		}()
		if d, err = decompressErofs(ctx, ra, desc, config, f); err != nil {
			return emptyDesc, err
		}
		d.MediaType = mediaType
		image = f
	} else {
		image = ra
	}

	var fsys fs.FS
	fsys, err = goerofs.Open(image)
	if err == nil {
		err = checkCompressedReadable(ctx, fsys)
	}
	if errors.Is(err, goerofs.ErrNotImplemented) {
		var cleanup func()
		fsys, cleanup, err = fsckErofs(ctx, image, d.Size, err)
		if err == nil {
			defer cleanup()
		}
	}
	if err != nil {
		return emptyDesc, fmt.Errorf("failed to open erofs layer %s: %w", desc.Digest, err)
	}

	// As in Apply.
	if s.mount != nil && len(mounts) > 1 {
		var b [3]byte
		// Ignore read failures, just decreases uniqueness
		rand.Read(b[:])
		id := fmt.Sprintf("fs-diffapply-%d-%s", t1.Nanosecond(), base64.URLEncoding.EncodeToString(b[:]))
		info, err := s.mount.Activate(ctx, id, mounts)
		if err == nil {
			defer s.mount.Deactivate(ctx, id)
			mounts = info.System
		} else if !errdefs.IsNotImplemented(err) {
			return emptyDesc, fmt.Errorf("failed to activate mounts: %w", err)
		}
	}

	pr, pw := io.Pipe()
	errCh := make(chan error, 1)
	go func() {
		err := erofsutils.WriteTar(ctx, fsys, pw)
		pw.CloseWithError(err)
		errCh <- err
	}()
	err = apply(ctx, mounts, pr, config.SyncFs)
	if err == nil {
		// Read any trailing data
		_, err = io.Copy(io.Discard, pr)
	}
	pr.CloseWithError(errors.New("erofs layer apply finished"))
	if werr := <-errCh; err == nil {
		err = werr
	}
	if err != nil {
		return emptyDesc, err
	}
	if config.Progress != nil {
		config.Progress(ra.Size())
	}
	return d, nil
}

// checkCompressedReadable returns the error of go-erofs reading the first
// compressed file of fsys, if any. go-erofs opens some images whose files it
// cannot read, such as ones in the legacy LZ4 format: this finds them before
// any file is applied.
func checkCompressedReadable(ctx context.Context, fsys fs.FS) error {
	return fs.WalkDir(fsys, ".", func(p string, de fs.DirEntry, err error) error {
		if err == nil {
			err = ctx.Err()
		}
		if err != nil || !de.Type().IsRegular() {
			return err
		}
		fi, err := de.Info()
		if err != nil {
			return err
		}
		// EROFS_INODE_COMPRESSED_FULL and EROFS_INODE_COMPRESSED_COMPACT
		if st, ok := fi.Sys().(*goerofs.Stat); !ok || fi.Size() == 0 || (st.InodeLayout != 1 && st.InodeLayout != 3) {
			return nil
		}
		f, err := fsys.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()
		if _, err := f.Read(make([]byte, 1)); err != nil {
			return err
		}
		return fs.SkipAll
	})
}

// decompressErofs writes the decompressed EROFS image of desc to w, and
// returns its size and digest.
func decompressErofs(ctx context.Context, ra content.ReaderAt, desc ocispec.Descriptor, config diff.ApplyConfig, w io.Writer) (ocispec.Descriptor, error) {
	// Mimic the OCI layer media type so that the stream processors for zstd
	// (and any configured ones, such as decryption) can be reused.
	var (
		err        error
		processors []diff.StreamProcessor
	)
	processor := diff.NewProcessorChain(ocispec.MediaTypeImageLayerZstd, content.NewReader(ra))
	processors = append(processors, processor)
	for {
		if processor, err = diff.GetProcessor(ctx, processor, config.ProcessorPayloads); err != nil {
			return emptyDesc, fmt.Errorf("failed to get stream processor for %s: %w", desc.MediaType, err)
		}
		processors = append(processors, processor)
		if processor.MediaType() == ocispec.MediaTypeImageLayer {
			break
		}
	}
	defer processor.Close()

	digester := digest.Canonical.Digester()
	n, err := io.Copy(io.MultiWriter(w, digester.Hash()), ctxReader{ctx, processor})
	if err != nil {
		return emptyDesc, fmt.Errorf("failed to decompress erofs layer %s: %w", desc.Digest, err)
	}
	for _, p := range processors {
		if ep, ok := p.(interface{ Err() error }); ok {
			if err := ep.Err(); err != nil {
				return emptyDesc, err
			}
		}
	}
	return ocispec.Descriptor{
		Size:   n,
		Digest: digester.Digest(),
	}, nil
}

// ctxReader stops reading once ctx is done, so that a cancelled apply stops
// copying the layer.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (r ctxReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}
