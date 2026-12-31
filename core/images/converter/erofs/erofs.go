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

package erofs

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/core/images/converter"
	"github.com/containerd/containerd/v2/core/images/converter/uncompress"
	"github.com/containerd/containerd/v2/internal/erofsutils"
	"github.com/containerd/containerd/v2/pkg/archive/compression"
	"github.com/containerd/containerd/v2/pkg/labels"
	"github.com/containerd/errdefs"
	"github.com/containerd/log"
	"github.com/containerd/platforms"
	"github.com/google/uuid"
)

type ConvertOpt func(*convertOptions)

type convertOptions struct {
	compressors     string
	mkfsExtraOpts   []string
	blobCompression string
}

// useMkfs reports whether the options require mkfs.erofs. The built-in Go
// converter is used otherwise.
func (o convertOptions) useMkfs() bool {
	return o.compressors != "" || len(o.mkfsExtraOpts) > 0
}

// WithCompressors sets the per-file compression algorithms for the EROFS
// image, e.g. "lz4". Setting it converts layers with mkfs.erofs from
// erofs-utils instead of the built-in Go converter.
func WithCompressors(compressors string) ConvertOpt {
	return func(opts *convertOptions) {
		opts.compressors = compressors
	}
}

// WithMkfsOptions sets extra options for mkfs.erofs. Setting it converts
// layers with mkfs.erofs from erofs-utils instead of the built-in Go
// converter.
func WithMkfsOptions(extraOpts []string) ConvertOpt {
	return func(opts *convertOptions) {
		opts.mkfsExtraOpts = extraOpts
	}
}

func WithBlobCompression(compression string) ConvertOpt {
	return func(opts *convertOptions) {
		opts.blobCompression = compression
	}
}

func LayerConvertFunc(opts ...ConvertOpt) converter.ConvertFunc {
	return func(ctx context.Context, cs content.Store, desc ocispec.Descriptor) (*ocispec.Descriptor, error) {
		var convertOpts convertOptions
		for _, opt := range opts {
			opt(&convertOpts)
		}

		if !images.IsLayerType(desc.MediaType) || erofsutils.IsErofsMediaType(desc.MediaType) {
			return nil, nil
		}

		// EROFS chunk-index and device layers are not filesystem images,
		// and a later layer addresses a device's bytes by offset.
		if desc.MediaType == images.MediaTypeErofsChunkIndex || desc.Annotations[images.AnnotationErofsRole] == images.ErofsRoleDevice {
			return nil, nil
		}

		if images.IsNonDistributable(desc.MediaType) {
			return nil, nil
		}

		info, err := cs.Info(ctx, desc.Digest)
		if err != nil {
			return nil, fmt.Errorf("failed to get content info: %w", err)
		}

		labelz := info.Labels
		if labelz == nil {
			labelz = make(map[string]string)
		}

		blob, err := os.CreateTemp("", "layer-*.erofs")
		if err != nil {
			return nil, fmt.Errorf("failed to create temp file: %w", err)
		}
		blobPath := blob.Name()
		blob.Close()

		defer func() {
			if err := os.Remove(blobPath); err != nil && !os.IsNotExist(err) {
				log.G(ctx).WithError(err).Warnf("failed to remove temp file %s", blobPath)
			}
		}()

		if _, err := ConvertLayerToErofs(ctx, cs, desc, blobPath, opts...); err != nil {
			return nil, err
		}

		erofsFile, err := os.Open(blobPath)
		if err != nil {
			return nil, fmt.Errorf("failed to open converted file: %w", err)
		}
		defer erofsFile.Close()

		ref := fmt.Sprintf("convert-erofs-from-%s", desc.Digest)
		w, err := content.OpenWriter(ctx, cs, content.WithRef(ref))
		if err != nil {
			return nil, fmt.Errorf("failed to open content writer: %w", err)
		}
		defer w.Close()

		if err := w.Truncate(0); err != nil {
			return nil, fmt.Errorf("failed to truncate writer: %w", err)
		}

		mediaType := images.MediaTypeErofsLayer

		if convertOpts.blobCompression == "zstd" {
			zw, err := compression.CompressStream(w, compression.Zstd)
			if err != nil {
				return nil, fmt.Errorf("failed to create zstd compressor: %w", err)
			}
			digester := digest.Canonical.Digester()
			if _, err := io.Copy(io.MultiWriter(zw, digester.Hash()), erofsFile); err != nil {
				zw.Close()
				return nil, fmt.Errorf("failed to compress EROFS blob: %w", err)
			}
			if err := zw.Close(); err != nil {
				return nil, fmt.Errorf("failed to finalize zstd stream: %w", err)
			}
			labelz[labels.LabelUncompressed] = digester.Digest().String()
			mediaType = images.MediaTypeErofsLayer + "+" + convertOpts.blobCompression
		} else {
			if _, err = io.Copy(w, erofsFile); err != nil {
				return nil, fmt.Errorf("failed to copy to content store: %w", err)
			}
			labelz[labels.LabelUncompressed] = w.Digest().String()
		}

		if err = w.Commit(ctx, 0, w.Digest(), content.WithLabels(labelz)); err != nil && !errdefs.IsAlreadyExists(err) {
			return nil, fmt.Errorf("failed to commit: %w", err)
		}

		cInfo, err := cs.Info(ctx, w.Digest())
		if err != nil {
			return nil, fmt.Errorf("failed to get content info: %w", err)
		}

		newDesc := desc
		newDesc.MediaType = mediaType
		newDesc.Digest = w.Digest()
		newDesc.Size = cInfo.Size
		// An uncompressed-digest annotation describes the source layer. Left
		// on the converted layer it would be taken as the digest of the
		// EROFS blob, which unpacking then fails to verify.
		if _, ok := desc.Annotations[images.AnnotationErofsUncompressedDigest]; ok {
			newDesc.Annotations = maps.Clone(desc.Annotations)
			delete(newDesc.Annotations, images.AnnotationErofsUncompressedDigest)
		}
		return &newDesc, nil
	}
}

// ConvertLayerToErofs converts a single OCI layer blob (desc) into a
// directly-mountable erofs image written to outPath, and returns the layer's
// uncompressed digest (diffID). It is the shared conversion step behind both
// LayerConvertFunc (which then stores the blob in the content store) and
// BuildLayerCache (which stores it in the layer content cache).
func ConvertLayerToErofs(ctx context.Context, cs content.Store, desc ocispec.Descriptor, outPath string, opts ...ConvertOpt) (digest.Digest, error) {
	var copts convertOptions
	for _, opt := range opts {
		opt(&copts)
	}

	uncompressedDesc := &desc
	if !uncompress.IsUncompressedType(desc.MediaType) {
		var err error
		uncompressedDesc, err = uncompress.LayerConvertFunc(ctx, cs, desc)
		if err != nil {
			return "", err
		}
		if uncompressedDesc == nil {
			return "", fmt.Errorf("unexpectedly got the same blob after decompression (%s, %q)", desc.Digest, desc.MediaType)
		}
		log.G(ctx).Debugf("uncompressed %s into %s", desc.Digest, uncompressedDesc.Digest)
	}

	ra, err := cs.ReaderAt(ctx, *uncompressedDesc)
	if err != nil {
		return "", fmt.Errorf("failed to get reader: %w", err)
	}
	defer ra.Close()

	// The UUID is derived from the uncompressed digest (diffID), the key the
	// layer content cache uses, so the blob does not depend on how the source
	// was compressed. mkfs.erofs records it; go-erofs does not yet. With the
	// Go converter the blob is a deterministic function of the layer content:
	// go-erofs derives the image build time from the entries.
	u := uuid.NewSHA1(uuid.NameSpaceURL, []byte("erofs:blobs/"+uncompressedDesc.Digest))
	if copts.useMkfs() {
		var mkfsArgs []string
		if copts.compressors != "" {
			mkfsArgs = append(mkfsArgs, "-z"+copts.compressors, "-C", "65536")
		}
		mkfsArgs = append(mkfsArgs, copts.mkfsExtraOpts...)
		mkfsArgs = erofsutils.AddDefaultMkfsOpts(mkfsArgs)
		if err := erofsutils.MkfsConvertTar(ctx, content.NewReader(ra), outPath, u.String(), mkfsArgs); err != nil {
			return "", fmt.Errorf("failed to convert to EROFS: %w", err)
		}
	} else if err := erofsutils.ConvertTarErofs(ctx, content.NewReader(ra), outPath, u.String()); err != nil {
		return "", fmt.Errorf("failed to convert to EROFS: %w", err)
	}
	log.G(ctx).Debugf("converted %s to EROFS", desc.Digest)
	return uncompressedDesc.Digest, nil
}

func UpdateManifestPlatform(ctx context.Context, cs content.Store, originalDesc, convertedDesc ocispec.Descriptor) (*ocispec.Descriptor, error) {
	if !images.IsManifestType(convertedDesc.MediaType) {
		return nil, nil
	}

	var manifest ocispec.Manifest
	manifestLabels, err := converter.ReadJSON(ctx, cs, &manifest, convertedDesc)
	if err != nil {
		return nil, err
	}

	var platform ocispec.Platform
	if originalDesc.Platform != nil {
		platform = *originalDesc.Platform
	} else {
		configPlatform, err := images.ConfigPlatform(ctx, cs, manifest.Config)
		if err != nil {
			return nil, err
		}
		platform = configPlatform
	}

	normalized := platforms.Normalize(platform)
	if !slices.Contains(normalized.OSFeatures, "erofs") {
		normalized.OSFeatures = append(normalized.OSFeatures, "erofs")
		normalized = platforms.Normalize(normalized)
	}

	var cfg converter.DualConfig
	configLabels, err := converter.ReadJSON(ctx, cs, &cfg, manifest.Config)
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(normalized.OSFeatures)
	if err != nil {
		return nil, err
	}
	cfg["os.features"] = (*json.RawMessage)(&b)
	newConfig, err := converter.WriteJSON(ctx, cs, &cfg, manifest.Config, configLabels)
	if err != nil {
		return nil, err
	}

	if manifestLabels == nil {
		manifestLabels = make(map[string]string)
	}
	converter.ClearGCLabels(manifestLabels, manifest.Config.Digest)
	manifestLabels["containerd.io/gc.ref.content.config"] = newConfig.Digest.String()
	manifest.Config = *newConfig

	newManifestDesc, err := converter.WriteJSON(ctx, cs, &manifest, convertedDesc, manifestLabels)
	if err != nil {
		return nil, err
	}
	newManifestDesc.Platform = &normalized
	return newManifestDesc, nil
}
