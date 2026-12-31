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

package converter

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/containerd/platforms"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/core/images/imagetest"
	"github.com/containerd/containerd/v2/plugins/content/local"
)

// TestConvertManifestKeepsDeviceAndChunkIndexLayers verifies that device and
// standalone chunk-index layers keep their descriptors when a manifest is
// converted, without their content being read. A device is applied according
// to its media type, so a device with a Docker layer media type must not get
// the OCI "+gzip" media type, and must not lose its annotations.
func TestConvertManifestKeepsDeviceAndChunkIndexLayers(t *testing.T) {
	for _, docker2oci := range []bool{true, false} {
		name := "KeepDockerMediaTypes"
		if docker2oci {
			name = "Docker2OCI"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			cs, err := local.NewStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			write := func(mediaType string, b []byte) ocispec.Descriptor {
				t.Helper()
				desc := ocispec.Descriptor{MediaType: mediaType, Digest: digest.FromBytes(b), Size: int64(len(b))}
				if err := content.WriteBlob(ctx, cs, desc.Digest.String(), bytes.NewReader(b), desc); err != nil {
					t.Fatal(err)
				}
				return desc
			}
			writeJSON := func(mediaType string, v any) ocispec.Descriptor {
				t.Helper()
				b, err := json.Marshal(v)
				if err != nil {
					t.Fatal(err)
				}
				return write(mediaType, b)
			}

			device := write(images.MediaTypeDockerSchema2LayerGzip, []byte("opaque device data"))
			device.Annotations = map[string]string{images.AnnotationErofsRole: images.ErofsRoleDevice}
			meta := write(images.MediaTypeErofs, []byte("erofs metadata"))
			// Starts with the gzip magic number, so looking up its DiffID
			// would fail to decompress it.
			chunkIndex := write(images.MediaTypeErofsChunkIndex, []byte{0x1f, 0x8b, 0x08, 'i', 'n', 'd', 'e', 'x'})
			config := writeJSON(ocispec.MediaTypeImageConfig, ocispec.Image{
				Platform: ocispec.Platform{OS: "linux", Architecture: "amd64"},
				RootFS:   ocispec.RootFS{Type: "layers"},
			})
			manifest := writeJSON(ocispec.MediaTypeImageManifest, ocispec.Manifest{
				MediaType: ocispec.MediaTypeImageManifest,
				Config:    config,
				Layers:    []ocispec.Descriptor{device, meta, chunkIndex},
			})

			// The layer convert function rewrites the annotations of every
			// layer it is given, so the manifest is always rewritten.
			layerConvert := func(_ context.Context, _ content.Store, desc ocispec.Descriptor) (*ocispec.Descriptor, error) {
				if desc.Digest == device.Digest || desc.Digest == chunkIndex.Digest {
					t.Errorf("layer convert function called for layer %s", desc.MediaType)
				}
				desc.Annotations = map[string]string{"test.converted": "true"}
				return &desc, nil
			}
			hooks := ConvertHooks{
				PostConvertHook: func(_ context.Context, _ content.Store, desc ocispec.Descriptor, newDesc *ocispec.Descriptor) (*ocispec.Descriptor, error) {
					if desc.Digest == device.Digest || desc.Digest == chunkIndex.Digest {
						t.Errorf("post convert hook called for layer %s", desc.MediaType)
					}
					return newDesc, nil
				},
			}

			newDesc, err := IndexConvertFuncWithHook(layerConvert, docker2oci, platforms.All, hooks)(ctx, cs, manifest)
			if err != nil {
				t.Fatal(err)
			}
			if newDesc == nil {
				t.Fatal("manifest was not converted")
			}
			var got ocispec.Manifest
			if _, err := ReadJSON(ctx, cs, &got, *newDesc); err != nil {
				t.Fatal(err)
			}
			if len(got.Layers) != 3 {
				t.Fatalf("converted manifest has %d layers, want 3", len(got.Layers))
			}
			if !reflect.DeepEqual(got.Layers[0], device) {
				t.Errorf("device layer = %+v, want %+v", got.Layers[0], device)
			}
			if got.Layers[1].Annotations["test.converted"] != "true" {
				t.Errorf("metadata layer was not converted: %+v", got.Layers[1])
			}
			if !reflect.DeepEqual(got.Layers[2], chunkIndex) {
				t.Errorf("chunk-index layer = %+v, want %+v", got.Layers[2], chunkIndex)
			}
		})
	}
}

// TestConvertManifestKeepsDeviceGCLabel verifies that a device layer keeps its
// GC reference when a layer with the same digest is converted.
func TestConvertManifestKeepsDeviceGCLabel(t *testing.T) {
	ctx := context.Background()
	cs := imagetest.NewContentStore(ctx, t).Store
	write := func(mediaType string, b []byte, labels map[string]string) ocispec.Descriptor {
		t.Helper()
		desc := ocispec.Descriptor{MediaType: mediaType, Digest: digest.FromBytes(b), Size: int64(len(b))}
		if err := content.WriteBlob(ctx, cs, desc.Digest.String(), bytes.NewReader(b), desc, content.WithLabels(labels)); err != nil {
			t.Fatal(err)
		}
		return desc
	}
	writeJSON := func(mediaType string, v any, labels map[string]string) ocispec.Descriptor {
		t.Helper()
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return write(mediaType, b, labels)
	}

	// The same blob is an ordinary layer and a device.
	layer := write(images.MediaTypeErofs, []byte("shared blob"), nil)
	device := layer
	device.MediaType = "application/octet-stream"
	device.Annotations = map[string]string{images.AnnotationErofsRole: images.ErofsRoleDevice}
	meta := write(images.MediaTypeErofs, []byte("erofs metadata"), nil)
	converted := write(images.MediaTypeErofs, []byte("converted blob"), nil)
	config := writeJSON(ocispec.MediaTypeImageConfig, ocispec.Image{
		Platform: ocispec.Platform{OS: "linux", Architecture: "amd64"},
		RootFS:   ocispec.RootFS{Type: "layers"},
	}, nil)
	manifest := writeJSON(ocispec.MediaTypeImageManifest, ocispec.Manifest{
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    config,
		Layers:    []ocispec.Descriptor{layer, device, meta},
	}, map[string]string{
		"containerd.io/gc.ref.content.config": config.Digest.String(),
		"containerd.io/gc.ref.content.l.0":    layer.Digest.String(),
		"containerd.io/gc.ref.content.l.1":    device.Digest.String(),
		"containerd.io/gc.ref.content.l.2":    meta.Digest.String(),
	})

	layerConvert := func(_ context.Context, _ content.Store, desc ocispec.Descriptor) (*ocispec.Descriptor, error) {
		if desc.Digest != layer.Digest {
			return nil, nil
		}
		return &converted, nil
	}
	newDesc, err := DefaultIndexConvertFunc(layerConvert, false, platforms.All)(ctx, cs, manifest)
	if err != nil {
		t.Fatal(err)
	}
	if newDesc == nil {
		t.Fatal("manifest was not converted")
	}
	info, err := cs.Info(ctx, newDesc.Digest)
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]digest.Digest{
		"containerd.io/gc.ref.content.l.0": converted.Digest,
		"containerd.io/gc.ref.content.l.1": device.Digest,
		"containerd.io/gc.ref.content.l.2": meta.Digest,
	} {
		if got := info.Labels[key]; got != want.String() {
			t.Errorf("label %s = %q, want %q", key, got, want)
		}
	}
}

// TestConvertManifestKeepsDeviceGCLabelWithConfig verifies that a device layer
// keeps its GC reference when it shares its digest with a config that is
// rewritten.
func TestConvertManifestKeepsDeviceGCLabelWithConfig(t *testing.T) {
	ctx := context.Background()
	cs := imagetest.NewContentStore(ctx, t).Store
	write := func(mediaType string, b []byte) ocispec.Descriptor {
		t.Helper()
		desc := ocispec.Descriptor{MediaType: mediaType, Digest: digest.FromBytes(b), Size: int64(len(b))}
		if err := content.WriteBlob(ctx, cs, desc.Digest.String(), bytes.NewReader(b), desc); err != nil {
			t.Fatal(err)
		}
		return desc
	}

	// Converting the tar layer changes its DiffID, so the config is rewritten.
	layer := write(ocispec.MediaTypeImageLayer, []byte("tar layer"))
	converted := write(ocispec.MediaTypeImageLayer, []byte("converted tar layer"))
	configJSON, err := json.Marshal(ocispec.Image{
		Platform: ocispec.Platform{OS: "linux", Architecture: "amd64"},
		RootFS:   ocispec.RootFS{Type: "layers", DiffIDs: []digest.Digest{layer.Digest}},
	})
	if err != nil {
		t.Fatal(err)
	}
	config := write(ocispec.MediaTypeImageConfig, configJSON)
	// The original config blob is also a device.
	device := config
	device.MediaType = "application/octet-stream"
	device.Annotations = map[string]string{images.AnnotationErofsRole: images.ErofsRoleDevice}
	meta := write(images.MediaTypeErofs, []byte("erofs metadata"))

	manifestJSON, err := json.Marshal(ocispec.Manifest{
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    config,
		Layers:    []ocispec.Descriptor{layer, device, meta},
	})
	if err != nil {
		t.Fatal(err)
	}
	manifest := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageManifest,
		Digest:    digest.FromBytes(manifestJSON),
		Size:      int64(len(manifestJSON)),
	}
	if err := content.WriteBlob(ctx, cs, manifest.Digest.String(), bytes.NewReader(manifestJSON), manifest, content.WithLabels(map[string]string{
		"containerd.io/gc.ref.content.config": config.Digest.String(),
		"containerd.io/gc.ref.content.l.0":    layer.Digest.String(),
		"containerd.io/gc.ref.content.l.1":    device.Digest.String(),
		"containerd.io/gc.ref.content.l.2":    meta.Digest.String(),
	})); err != nil {
		t.Fatal(err)
	}

	layerConvert := func(_ context.Context, _ content.Store, desc ocispec.Descriptor) (*ocispec.Descriptor, error) {
		if desc.Digest != layer.Digest {
			return nil, nil
		}
		return &converted, nil
	}
	newDesc, err := DefaultIndexConvertFunc(layerConvert, false, platforms.All)(ctx, cs, manifest)
	if err != nil {
		t.Fatal(err)
	}
	if newDesc == nil {
		t.Fatal("manifest was not converted")
	}
	var newManifest ocispec.Manifest
	if _, err := ReadJSON(ctx, cs, &newManifest, *newDesc); err != nil {
		t.Fatal(err)
	}
	if newManifest.Config.Digest == config.Digest {
		t.Fatal("config was not rewritten")
	}
	info, err := cs.Info(ctx, newDesc.Digest)
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]digest.Digest{
		"containerd.io/gc.ref.content.config": newManifest.Config.Digest,
		"containerd.io/gc.ref.content.l.0":    converted.Digest,
		"containerd.io/gc.ref.content.l.1":    device.Digest,
		"containerd.io/gc.ref.content.l.2":    meta.Digest,
	} {
		if got := info.Labels[key]; got != want.String() {
			t.Errorf("label %s = %q, want %q", key, got, want)
		}
	}
}

// TestConvertManifestDropsSnapshotGCLabel verifies that a manifest rewritten
// with converted layers does not keep the source manifest's snapshot
// reference, and that one rewritten with the same layers does.
func TestConvertManifestDropsSnapshotGCLabel(t *testing.T) {
	const snapshotLabel = "containerd.io/gc.ref.snapshot.erofs"
	for _, tc := range []struct {
		name         string
		convertLayer bool
		want         bool
	}{
		{name: "LayerConverted", convertLayer: true, want: false},
		{name: "MediaTypeOnly", convertLayer: false, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			cs := imagetest.NewContentStore(ctx, t).Store
			write := func(mediaType string, b []byte) ocispec.Descriptor {
				t.Helper()
				desc := ocispec.Descriptor{MediaType: mediaType, Digest: digest.FromBytes(b), Size: int64(len(b))}
				if err := content.WriteBlob(ctx, cs, desc.Digest.String(), bytes.NewReader(b), desc); err != nil {
					t.Fatal(err)
				}
				return desc
			}

			layer := write(ocispec.MediaTypeImageLayer, []byte("tar layer"))
			converted := write(ocispec.MediaTypeImageLayer, []byte("converted tar layer"))
			meta := write(images.MediaTypeErofs, []byte("erofs metadata"))
			configJSON, err := json.Marshal(ocispec.Image{
				Platform: ocispec.Platform{OS: "linux", Architecture: "amd64"},
			})
			if err != nil {
				t.Fatal(err)
			}
			config := write(ocispec.MediaTypeImageConfig, configJSON)

			// The Docker manifest media type makes docker2oci rewrite the
			// manifest even when no layer is converted.
			manifestJSON, err := json.Marshal(ocispec.Manifest{
				MediaType: images.MediaTypeDockerSchema2Manifest,
				Config:    config,
				Layers:    []ocispec.Descriptor{layer, meta},
			})
			if err != nil {
				t.Fatal(err)
			}
			manifest := ocispec.Descriptor{
				MediaType: images.MediaTypeDockerSchema2Manifest,
				Digest:    digest.FromBytes(manifestJSON),
				Size:      int64(len(manifestJSON)),
			}
			if err := content.WriteBlob(ctx, cs, manifest.Digest.String(), bytes.NewReader(manifestJSON), manifest, content.WithLabels(map[string]string{
				"containerd.io/gc.ref.content.config": config.Digest.String(),
				"containerd.io/gc.ref.content.l.0":    layer.Digest.String(),
				"containerd.io/gc.ref.content.l.1":    meta.Digest.String(),
				snapshotLabel:                         "sha256:" + strings.Repeat("a", 64),
			})); err != nil {
				t.Fatal(err)
			}

			layerConvert := func(_ context.Context, _ content.Store, desc ocispec.Descriptor) (*ocispec.Descriptor, error) {
				if !tc.convertLayer || desc.Digest != layer.Digest {
					return nil, nil
				}
				return &converted, nil
			}
			newDesc, err := DefaultIndexConvertFunc(layerConvert, true, platforms.All)(ctx, cs, manifest)
			if err != nil {
				t.Fatal(err)
			}
			if newDesc == nil {
				t.Fatal("manifest was not converted")
			}
			info, err := cs.Info(ctx, newDesc.Digest)
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := info.Labels[snapshotLabel]; ok != tc.want {
				t.Errorf("label %s present = %v, want %v", snapshotLabel, ok, tc.want)
			}
		})
	}
}
