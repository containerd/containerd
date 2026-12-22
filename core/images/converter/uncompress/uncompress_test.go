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

package uncompress

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"testing"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/core/images/converter"
	"github.com/containerd/containerd/v2/pkg/labels"
	"github.com/containerd/containerd/v2/plugins/content/local"
	"github.com/containerd/platforms"
)

// sequentialStore returns readers which only support sequential reads.
type sequentialStore struct {
	content.Store
}

func (s sequentialStore) ReaderAt(ctx context.Context, desc ocispec.Descriptor) (content.ReaderAt, error) {
	ra, err := s.Store.ReaderAt(ctx, desc)
	if err != nil {
		return nil, err
	}
	return sequentialReaderAt{ra}, nil
}

// sequentialReaderAt fails ReadAt, so content can only be read through the
// reader returned by Reader, as content.NewReader does.
type sequentialReaderAt struct {
	content.ReaderAt
}

func (ra sequentialReaderAt) ReadAt([]byte, int64) (int, error) {
	return 0, errors.New("ReadAt called on a sequential reader")
}

func (ra sequentialReaderAt) Reader() io.Reader {
	return io.NewSectionReader(ra.ReaderAt, 0, ra.Size())
}

func TestLayerConvertFuncReadsSequentially(t *testing.T) {
	ctx := context.Background()
	cs, err := local.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	uncompressed := bytes.Repeat([]byte("layer content "), 4096)
	var compressed bytes.Buffer
	gw := gzip.NewWriter(&compressed)
	if _, err := gw.Write(uncompressed); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	desc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageLayerGzip,
		Digest:    digest.FromBytes(compressed.Bytes()),
		Size:      int64(compressed.Len()),
	}
	if err := content.WriteBlob(ctx, cs, "layer", bytes.NewReader(compressed.Bytes()), desc); err != nil {
		t.Fatal(err)
	}

	newDesc, err := LayerConvertFunc(ctx, sequentialStore{cs}, desc)
	if err != nil {
		t.Fatal(err)
	}
	if newDesc.MediaType != ocispec.MediaTypeImageLayer {
		t.Errorf("media type = %q, want %q", newDesc.MediaType, ocispec.MediaTypeImageLayer)
	}
	if want := digest.FromBytes(uncompressed); newDesc.Digest != want {
		t.Errorf("digest = %s, want %s", newDesc.Digest, want)
	}
}

// TestLayerConvertFuncSkipsErofs verifies that EROFS and chunk-index layers,
// compressed or not, are left as they are.
func TestLayerConvertFuncSkipsErofs(t *testing.T) {
	ctx := context.Background()
	cs, err := local.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	for _, mt := range []string{
		images.MediaTypeErofs,
		images.MediaTypeErofs + "+zstd",
		images.MediaTypeErofsLayer + "+zstd",
		images.MediaTypeErofsChunkIndex,
	} {
		b := []byte("not a tar archive")
		desc := ocispec.Descriptor{MediaType: mt, Digest: digest.FromBytes(b), Size: int64(len(b))}
		if err := content.WriteBlob(ctx, cs, desc.Digest.String(), bytes.NewReader(b), desc); err != nil {
			t.Fatal(err)
		}
		got, err := LayerConvertFunc(ctx, cs, desc)
		if err != nil {
			t.Errorf("LayerConvertFunc(%s) returned error: %v", mt, err)
		}
		if got != nil {
			t.Errorf("LayerConvertFunc(%s) = %+v, want no conversion", mt, got)
		}
	}
}

// TestLayerConvertFuncSkipsDeviceLayers verifies that a device layer of the
// EROFS image layer format specification is left as it is, whatever its
// media type: the media type of a decompressed device would still describe
// the compressed blob.
func TestLayerConvertFuncSkipsDeviceLayers(t *testing.T) {
	ctx := context.Background()
	cs, err := local.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	for _, mt := range []string{
		"application/vnd.oci.image.layer.device+zstd",
		ocispec.MediaTypeImageLayerGzip,
	} {
		if !images.IsLayerType(mt) {
			t.Fatalf("%s is not a layer type", mt)
		}
		b := []byte("device " + mt)
		desc := ocispec.Descriptor{
			MediaType:   mt,
			Digest:      digest.FromBytes(b),
			Size:        int64(len(b)),
			Annotations: map[string]string{images.AnnotationErofsRole: images.ErofsRoleDevice},
		}
		if err := content.WriteBlob(ctx, cs, desc.Digest.String(), bytes.NewReader(b), desc); err != nil {
			t.Fatal(err)
		}
		got, err := LayerConvertFunc(ctx, cs, desc)
		if err != nil {
			t.Errorf("LayerConvertFunc(%s) returned error: %v", mt, err)
		}
		if got != nil {
			t.Errorf("LayerConvertFunc(%s) = %+v, want no conversion", mt, got)
		}
	}
}

// TestConvertManifestSkipsDeviceLayers verifies that converting a manifest
// does not read a device layer to find its DiffID. A raw device is opaque
// data: one that starts with the gzip magic number is not a gzip stream.
func TestConvertManifestSkipsDeviceLayers(t *testing.T) {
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

	device := write("application/octet-stream", append([]byte{0x1f, 0x8b, 0x08}, []byte("opaque device data, not a gzip stream")...))
	device.Annotations = map[string]string{images.AnnotationErofsRole: images.ErofsRoleDevice}
	meta := write(images.MediaTypeErofs, []byte("erofs metadata"))
	config := writeJSON(ocispec.MediaTypeImageConfig, ocispec.Image{
		Platform: ocispec.Platform{OS: "linux", Architecture: "amd64"},
		RootFS:   ocispec.RootFS{Type: "layers"},
	})
	manifest := writeJSON(ocispec.MediaTypeImageManifest, ocispec.Manifest{
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    config,
		Layers:    []ocispec.Descriptor{device, meta},
	})

	convert := converter.DefaultIndexConvertFunc(LayerConvertFunc, false, platforms.All)
	newDesc, err := convert(ctx, cs, manifest)
	if err != nil {
		t.Fatal(err)
	}
	if newDesc != nil {
		t.Errorf("manifest was converted to %v, want it unchanged", newDesc)
	}
	info, err := cs.Info(ctx, device.Digest)
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := info.Labels[labels.LabelUncompressed]; ok {
		t.Errorf("device blob has label %s=%s", labels.LabelUncompressed, v)
	}
}
