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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/errdefs"
	"github.com/opencontainers/go-digest"
	specs "github.com/opencontainers/image-spec/specs-go"
	"github.com/opencontainers/image-spec/specs-go/v1"
)

// memoryProvider serves blobs from a map, standing in for the content store.
type memoryProvider map[digest.Digest][]byte

func (m memoryProvider) ReaderAt(ctx context.Context, desc v1.Descriptor) (content.ReaderAt, error) {
	blob, ok := m[desc.Digest]
	if !ok {
		return nil, errdefs.ErrNotFound
	}
	return newByteReaderAt(blob), nil
}

func (m memoryProvider) Info(ctx context.Context, dgst digest.Digest) (content.Info, error) {
	blob, ok := m[dgst]
	if !ok {
		return content.Info{}, errdefs.ErrNotFound
	}
	return content.Info{Digest: dgst, Size: int64(len(blob))}, nil
}

type byteReaderAt struct {
	blob []byte
}

func newByteReaderAt(blob []byte) *byteReaderAt { return &byteReaderAt{blob: blob} }

func (r *byteReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 || off >= int64(len(r.blob)) {
		return 0, errdefs.ErrNotFound
	}
	n := copy(p, r.blob[off:])
	if n < len(p) {
		return n, fmt.Errorf("short read: %w", errdefs.ErrNotFound)
	}
	return n, nil
}

func (r *byteReaderAt) Close() error { return nil }

func (r *byteReaderAt) Size() int64 { return int64(len(r.blob)) }

// checkpointIndexProvider builds the image the CRIU/kata checkpoint flow
// produces: an OCI index whose manifests list one
// application/vnd.containerd.container.criu.checkpoint.criu.tar descriptor.
func checkpointIndexProvider(t *testing.T, payloads ...[]byte) (imageStoreGetter, memoryProvider, digest.Digest) {
	t.Helper()
	blobs := memoryProvider{}
	var manifests []v1.Descriptor
	for _, payload := range payloads {
		dgst := digest.FromBytes(payload)
		blobs[dgst] = payload
		manifests = append(manifests, v1.Descriptor{
			MediaType: images.MediaTypeContainerd1Checkpoint,
			Digest:    dgst,
			Size:      int64(len(payload)),
		})
	}
	index := v1.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: v1.MediaTypeImageIndex,
		Manifests: manifests,
	}
	raw, err := json.Marshal(index)
	if err != nil {
		t.Fatal(err)
	}
	indexDgst := digest.FromBytes(raw)
	blobs[indexDgst] = raw
	getter := imageGetterFunc(func(ctx context.Context, name string) (images.Image, error) {
		if name != "osb15/gate3-ckpt:canary" {
			return images.Image{}, errdefs.ErrNotFound
		}
		return images.Image{
			Name:   name,
			Target: v1.Descriptor{MediaType: v1.MediaTypeImageIndex, Digest: indexDgst, Size: int64(len(raw))},
		}, nil
	})
	return getter, blobs, indexDgst
}

type imageStoreGetter = Getter
type imageGetterFunc func(ctx context.Context, name string) (images.Image, error)

func (f imageGetterFunc) Get(ctx context.Context, name string) (images.Image, error) {
	return f(ctx, name)
}

// TestGetImageCheckpointIndex proves the CRI image cache admits a checkpoint
// index image: the image id is the index digest and the size is the sum of the
// checkpoint payloads. The pre-patch behavior is a hard error
// ("get image id: unexpected media type ...criu.tar"), which keeps the image
// out of the CRI store entirely and blocks kubelet-driven restores.
func TestGetImageCheckpointIndex(t *testing.T) {
	payloads := [][]byte{bytes.Repeat([]byte("criu"), 64), bytes.Repeat([]byte("rw"), 32)}
	getter, blobs, indexDgst := checkpointIndexProvider(t, payloads...)
	s := NewStore(getter, blobs, nil)

	img, err := s.getImage(context.Background(), images.Image{Name: "osb15/gate3-ckpt:canary",
		Target: v1.Descriptor{MediaType: v1.MediaTypeImageIndex, Digest: indexDgst, Size: int64(len(blobs[indexDgst]))}}, nil)
	if err != nil {
		t.Fatalf("getImage must tolerate a checkpoint index image: %v", err)
	}
	if img.ID != indexDgst.String() {
		t.Fatalf("image ID = %q, want the checkpoint index digest %q", img.ID, indexDgst)
	}
	var want int64
	for _, p := range payloads {
		want += int64(len(p))
	}
	if img.Size != want {
		t.Fatalf("image Size = %d, want sum of checkpoint payloads %d", img.Size, want)
	}
}

// TestGetImageCheckpointIndexUnchangedForOrdinaryImages pins the ordinary
// path: an index without a checkpoint descriptor keeps failing the same way,
// so the tolerance cannot silently admit broken indexes.
func TestGetImageCheckpointIndexUnchangedForOrdinaryImages(t *testing.T) {
	manifestPayload := []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json"}`)
	blobs := memoryProvider{digest.FromBytes(manifestPayload): manifestPayload}
	// An index whose only manifest is NOT a checkpoint: images.Config still
	// rejects it today, and must keep rejecting it.
	index := v1.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: v1.MediaTypeImageIndex,
		Manifests: []v1.Descriptor{{
			MediaType: v1.MediaTypeImageManifest,
			Digest:    digest.FromBytes(manifestPayload),
			Size:      int64(len(manifestPayload)),
		}},
	}
	raw, err := json.Marshal(index)
	if err != nil {
		t.Fatal(err)
	}
	indexDgst := digest.FromBytes(raw)
	blobs[indexDgst] = raw
	s := NewStore(nil, blobs, nil)

	if _, err := s.getImage(context.Background(), images.Image{Name: "broken",
		Target: v1.Descriptor{MediaType: v1.MediaTypeImageIndex, Digest: indexDgst, Size: int64(len(raw))}}, nil); err == nil {
		t.Fatal("ordinary broken index must keep failing; checkpoint tolerance must not widen")
	}
}

// TestIsCheckpointIndex pins the detector on the exact media type.
func TestIsCheckpointIndex(t *testing.T) {
	ck := images.Image{Target: v1.Descriptor{
		MediaType:   v1.MediaTypeImageIndex,
		Annotations: map[string]string{"io.containerd.checkpoint.runtime": "io.containerd.kata.v2"},
	}}
	if !isCheckpointTarget(context.Background(), ck.Target, nil) {
		t.Fatal("annotated checkpoint index must be detected")
	}
}

// namespacedProvider mimics core/metadata.contentStore: every read requires a
// namespace in the context (NamespaceRequired), exactly like the bolt-backed
// store behind the CRI in-process client. Probe evidence 21-gate3-image-probe-run:
// the same image resolved fine over gRPC (default-ns interceptor) but the CRI
// in-process ReadBlob with context.Background() found nothing.
type namespacedProvider struct {
	memoryProvider
}

func (n namespacedProvider) ReaderAt(ctx context.Context, desc v1.Descriptor) (content.ReaderAt, error) {
	if _, ok := namespaces.Namespace(ctx); !ok {
		return nil, errdefs.ErrNotFound
	}
	return n.memoryProvider.ReaderAt(ctx, desc)
}

func (n namespacedProvider) Info(ctx context.Context, dgst digest.Digest) (content.Info, error) {
	if _, ok := namespaces.Namespace(ctx); !ok {
		return content.Info{}, errdefs.ErrNotFound
	}
	return n.memoryProvider.Info(ctx, dgst)
}

// TestIsCheckpointTargetBlobBranchRequiresNamespace pins the root cause of the
// 21 failures: the blob branch must carry the caller's context (namespaced),
// not context.Background(). A context.Background() here is ErrNotFound against
// the metadata store, silently disabling checkpoint detection in production
// while passing all memory-provider unit tests.
func TestIsCheckpointTargetBlobBranchRequiresNamespace(t *testing.T) {
	const repeatCount = 16
	payloads := [][]byte{bytes.Repeat([]byte("criu"), repeatCount)}
	getter, blobs, indexDgst := checkpointIndexProvider(t, payloads...)
	s := NewStore(getter, namespacedProvider{memoryProvider: blobs}, nil)

	ctx := namespaces.WithNamespace(context.Background(), "k8s.io")
	img, err := s.getImage(ctx, images.Image{Name: "osb15/gate3-ckpt:canary",
		Target: v1.Descriptor{MediaType: v1.MediaTypeImageIndex, Digest: indexDgst, Size: int64(len(blobs[indexDgst]))}}, nil)
	if err != nil {
		t.Fatalf("getImage with namespaced ctx must admit the checkpoint index: %v", err)
	}
	if img.ID != indexDgst.String() {
		t.Fatalf("image ID = %q, want %q", img.ID, indexDgst)
	}
}
