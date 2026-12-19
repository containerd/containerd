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
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/containerd/log"
	digest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/diff"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/pkg/archive/compression"
)

var emptyDesc = ocispec.Descriptor{}

// Differ applies the layers of CNCF ModelPack artifacts. It does not create
// diffs.
type Differ struct {
	store content.Provider
	mount mount.Manager
}

// NewDiffer returns a differ which extracts ModelPack layers onto the mounted
// filesystem, following the extraction rules of the ModelPack specification.
// An optional mount manager can be specified and it will take effect when applying.
func NewDiffer(cs content.Provider, mm mount.Manager) *Differ {
	return &Differ{
		store: cs,
		mount: mm,
	}
}

// Compare is not supported, the diff service falls through to the next differ.
func (d *Differ) Compare(ctx context.Context, lower, upper []mount.Mount, opts ...diff.Opt) (ocispec.Descriptor, error) {
	return emptyDesc, fmt.Errorf("modelpack differ does not create diffs: %w", errdefs.ErrNotImplemented)
}

// Apply extracts the ModelPack layer referred to by the descriptor onto the
// provided mounts. Layers of any other media type are left to other differs.
func (d *Differ) Apply(ctx context.Context, desc ocispec.Descriptor, mounts []mount.Mount, opts ...diff.ApplyOpt) (applied ocispec.Descriptor, err error) {
	raw := images.IsModelPackRawLayerType(desc.MediaType)
	if !raw && !images.IsModelPackTarLayerType(desc.MediaType) {
		return emptyDesc, fmt.Errorf("modelpack differ does not support media type %s: %w", desc.MediaType, errdefs.ErrNotImplemented)
	}

	t1 := time.Now()
	defer func() {
		if err == nil {
			log.G(ctx).WithFields(log.Fields{
				"d":      time.Since(t1),
				"digest": desc.Digest,
				"size":   desc.Size,
				"media":  desc.MediaType,
			}).Debug("modelpack diff applied")
		}
		// The layer is ours from here on. The diff service tries the next
		// differ on ErrNotImplemented, which would replace a failure of
		// this one with the unrelated error of a differ that cannot apply
		// the layer.
		if errdefs.IsNotImplemented(err) {
			err = fmt.Errorf("%s: %w", err.Error(), errdefs.ErrFailedPrecondition)
		}
	}()

	var config diff.ApplyConfig
	for _, o := range opts {
		if err := o(ctx, desc, &config); err != nil {
			return emptyDesc, fmt.Errorf("failed to apply config opt: %w", err)
		}
	}

	extract := extractTar
	if raw {
		f, err := rawFile(desc.Annotations)
		if err != nil {
			return emptyDesc, err
		}
		extract = func(ctx context.Context, dir string, r io.Reader) error {
			return extractRaw(ctx, dir, f, r)
		}
	}

	ra, err := d.store.ReaderAt(ctx, desc)
	if err != nil {
		return emptyDesc, fmt.Errorf("failed to get reader from content store: %w", err)
	}
	defer ra.Close()

	blob := &readCounter{r: content.NewReader(ra), progress: config.Progress}
	if config.Progress != nil {
		defer func() { config.Progress(blob.c) }()
	}

	var stream io.Reader = blob
	mediaType := desc.MediaType
	if base, _, compressed := strings.Cut(desc.MediaType, "+"); compressed {
		ds, err := compression.DecompressStream(blob)
		if err != nil {
			return emptyDesc, err
		}
		defer ds.Close()
		stream, mediaType = ds, base
	}

	digester := digest.Canonical.Digester()
	rc := &readCounter{r: io.TeeReader(stream, digester.Hash())}

	// See the same handling in core/diff/apply.
	if d.mount != nil && len(mounts) > 1 {
		var b [3]byte
		// Ignore read failures, just decreases uniqueness
		rand.Read(b[:])
		id := fmt.Sprintf("modelpack-diffapply-%d-%s", t1.Nanosecond(), base64.URLEncoding.EncodeToString(b[:]))
		info, err := d.mount.Activate(ctx, id, mounts)
		if err == nil {
			defer d.mount.Deactivate(ctx, id)
			mounts = info.System
		} else if !errdefs.IsNotImplemented(err) {
			return emptyDesc, fmt.Errorf("failed to activate mounts: %w", err)
		}
	}

	if err := withRoot(ctx, mounts, func(dir string) error {
		if err := extract(ctx, dir, rc); err != nil {
			return err
		}
		if config.SyncFs {
			return syncFs(dir)
		}
		return nil
	}); err != nil {
		return emptyDesc, err
	}

	// Read any trailing data
	if _, err := io.Copy(io.Discard, rc); err != nil {
		return emptyDesc, err
	}

	return ocispec.Descriptor{
		MediaType: mediaType,
		Size:      rc.c,
		Digest:    digester.Digest(),
	}, nil
}

// withRoot calls fn with a directory in which the mounts are accessible.
func withRoot(ctx context.Context, mounts []mount.Mount, fn func(dir string) error) error {
	if !mount.HasBindMounts && len(mounts) == 1 && mounts[0].Type == "bind" {
		return fn(mounts[0].Source)
	}
	return mount.WithTempMount(ctx, mounts, fn)
}

type readCounter struct {
	r        io.Reader
	c        int64
	progress func(int64)
}

func (rc *readCounter) Read(p []byte) (n int, err error) {
	if rc.progress != nil {
		rc.progress(rc.c)
	}
	n, err = rc.r.Read(p)
	if n > 0 {
		rc.c += int64(n)
	}
	return
}
