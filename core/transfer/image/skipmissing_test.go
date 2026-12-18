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

package image

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"sync"
	"testing"

	"github.com/containerd/errdefs"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/core/transfer/archive"
	"github.com/containerd/containerd/v2/core/transfer/local"
	contentlocal "github.com/containerd/containerd/v2/plugins/content/local"
)

// TestImportSkipMissing imports archives shaped like the output of
// "docker save" for a multi-platform image, where the image index references
// the manifests of every platform but only some of them are in the archive.
func TestImportSkipMissing(t *testing.T) {
	const name = "registry.test/image:latest"

	blob := func(mediaType string, v any) (ocispec.Descriptor, []byte) {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return ocispec.Descriptor{
			MediaType: mediaType,
			Digest:    digest.FromBytes(b),
			Size:      int64(len(b)),
		}, b
	}
	manifest := func(arch string) (ocispec.Descriptor, []byte) {
		desc, b := blob(ocispec.MediaTypeImageManifest, ocispec.Manifest{
			Versioned: specs.Versioned{SchemaVersion: 2},
			MediaType: ocispec.MediaTypeImageManifest,
			Config: ocispec.Descriptor{
				MediaType: ocispec.MediaTypeImageConfig,
				Digest:    digest.FromString("config-" + arch),
				Size:      1,
			},
		})
		desc.Platform = &ocispec.Platform{OS: "linux", Architecture: arch}
		return desc, b
	}

	amd64, amd64Blob := manifest("amd64")
	arm64, arm64Blob := manifest("arm64")
	imageIndex, imageIndexBlob := blob(ocispec.MediaTypeImageIndex, ocispec.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ocispec.MediaTypeImageIndex,
		Manifests: []ocispec.Descriptor{amd64, arm64},
	})
	imageIndex.Annotations = map[string]string{images.AnnotationImageName: name}
	_, layoutIndexBlob := blob(ocispec.MediaTypeImageIndex, ocispec.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		Manifests: []ocispec.Descriptor{imageIndex},
	})

	for _, tc := range []struct {
		Name string
		// Blobs are the blobs included in the archive
		Blobs [][]byte
		Opts  []StoreOpt
		// Imported is whether the image is expected to be imported,
		// otherwise a not found error is expected
		Imported bool
	}{
		{
			Name:     "Complete",
			Blobs:    [][]byte{imageIndexBlob, amd64Blob, arm64Blob},
			Imported: true,
		},
		{
			Name:  "MissingPlatform",
			Blobs: [][]byte{imageIndexBlob, amd64Blob},
		},
		{
			Name:     "SkipMissingPlatform",
			Blobs:    [][]byte{imageIndexBlob, amd64Blob},
			Opts:     []StoreOpt{WithSkipMissing},
			Imported: true,
		},
		{
			Name:     "SkipMissingComplete",
			Blobs:    [][]byte{imageIndexBlob, amd64Blob, arm64Blob},
			Opts:     []StoreOpt{WithSkipMissing},
			Imported: true,
		},
		{
			Name:  "SkipMissingRequestedPlatform",
			Blobs: [][]byte{imageIndexBlob, amd64Blob},
			Opts:  []StoreOpt{WithSkipMissing, WithPlatforms(*arm64.Platform)},
		},
		{
			Name:  "SkipMissingAllPlatforms",
			Blobs: [][]byte{imageIndexBlob},
			Opts:  []StoreOpt{WithSkipMissing},
		},
		{
			Name:  "SkipMissingImage",
			Blobs: [][]byte{amd64Blob, arm64Blob},
			Opts:  []StoreOpt{WithSkipMissing},
		},
	} {
		t.Run(tc.Name, func(t *testing.T) {
			ctx := context.Background()

			var buf bytes.Buffer
			tw := tar.NewWriter(&buf)
			files := map[string][]byte{
				ocispec.ImageLayoutFile: []byte(`{"imageLayoutVersion":"` + ocispec.ImageLayoutVersion + `"}`),
				ocispec.ImageIndexFile:  layoutIndexBlob,
			}
			for _, b := range tc.Blobs {
				files["blobs/sha256/"+digest.FromBytes(b).Encoded()] = b
			}
			for file, b := range files {
				if err := tw.WriteHeader(&tar.Header{Name: file, Mode: 0644, Size: int64(len(b))}); err != nil {
					t.Fatal(err)
				}
				if _, err := tw.Write(b); err != nil {
					t.Fatal(err)
				}
			}
			if err := tw.Close(); err != nil {
				t.Fatal(err)
			}

			cs, err := contentlocal.NewLabeledStore(t.TempDir(), &memoryLabelStore{labels: map[digest.Digest]map[string]string{}})
			if err != nil {
				t.Fatal(err)
			}
			imgs := newSimpleImageStore()

			// Marshal the store the same way it is sent to the transfer service
			a, err := NewStore("", append(tc.Opts, WithNamedPrefix("import", true))...).MarshalAny(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			var is Store
			if err := is.UnmarshalAny(ctx, nil, a); err != nil {
				t.Fatal(err)
			}

			err = local.NewTransferService(cs, imgs, local.TransferConfig{}).Transfer(ctx, archive.NewImageImportStream(&buf, ""), &is)
			if !tc.Imported {
				if !errdefs.IsNotFound(err) {
					t.Fatalf("expected not found error, got %v", err)
				}
				if l, _ := imgs.List(ctx); len(l) > 0 {
					t.Fatalf("unexpected images: %v", l)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			img, err := imgs.Get(ctx, name)
			if err != nil {
				t.Fatal(err)
			}
			if img.Target.Digest != imageIndex.Digest {
				t.Fatalf("unexpected image target %s, expected %s", img.Target.Digest, imageIndex.Digest)
			}
		})
	}
}

type memoryLabelStore struct {
	l      sync.Mutex
	labels map[digest.Digest]map[string]string
}

func (mls *memoryLabelStore) Get(d digest.Digest) (map[string]string, error) {
	mls.l.Lock()
	defer mls.l.Unlock()
	return mls.labels[d], nil
}

func (mls *memoryLabelStore) Set(d digest.Digest, labels map[string]string) error {
	mls.l.Lock()
	defer mls.l.Unlock()
	mls.labels[d] = labels
	return nil
}

func (mls *memoryLabelStore) Update(d digest.Digest, update map[string]string) (map[string]string, error) {
	mls.l.Lock()
	defer mls.l.Unlock()
	labels := maps.Clone(mls.labels[d])
	if labels == nil {
		labels = map[string]string{}
	}
	for k, v := range update {
		if v == "" {
			delete(labels, k)
		} else {
			labels[k] = v
		}
	}
	mls.labels[d] = labels
	return labels, nil
}
