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
	"testing"

	"github.com/containerd/platforms"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/images"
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
