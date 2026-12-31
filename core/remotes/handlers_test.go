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

package remotes

import (
	"bytes"
	"context"
	_ "crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"testing"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/plugins/content/local"
	"github.com/containerd/errdefs"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

func TestContextCustomKeyPrefix(t *testing.T) {
	ctx := context.Background()
	cmt := "testing/custom.media.type"
	ctx = WithMediaTypeKeyPrefix(ctx, images.MediaTypeDockerSchema2Layer, "bananas")
	ctx = WithMediaTypeKeyPrefix(ctx, cmt, "apples")

	// makes sure that even though we've supplied some custom handling, the built-in still works
	t.Run("normal supported case", func(t *testing.T) {
		desc := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageLayer}
		expected := "layer-"

		actual := MakeRefKey(ctx, desc)
		if actual != expected {
			t.Fatalf("unexpected ref key, expected %s, got: %s", expected, actual)
		}
	})

	t.Run("unknown media type", func(t *testing.T) {
		desc := ocispec.Descriptor{MediaType: "we.dont.know.what.this.is"}
		expected := "unknown-"

		actual := MakeRefKey(ctx, desc)
		if actual != expected {
			t.Fatalf("unexpected ref key, expected %s, got: %s", expected, actual)
		}
	})

	t.Run("overwrite supported media type", func(t *testing.T) {
		desc := ocispec.Descriptor{MediaType: images.MediaTypeDockerSchema2Layer}
		expected := "bananas-"

		actual := MakeRefKey(ctx, desc)
		if actual != expected {
			t.Fatalf("unexpected ref key, expected %s, got: %s", expected, actual)
		}
	})

	t.Run("custom media type", func(t *testing.T) {
		desc := ocispec.Descriptor{MediaType: cmt}
		expected := "apples-"

		actual := MakeRefKey(ctx, desc)
		if actual != expected {
			t.Fatalf("unexpected ref key, expected %s, got: %s", expected, actual)
		}
	})
}

//nolint:staticcheck // Non-distributable layers are deprecated
func TestSkipNonDistributableBlobs(t *testing.T) {
	ctx := context.Background()

	out, err := SkipNonDistributableBlobs(images.HandlerFunc(func(ctx context.Context, desc ocispec.Descriptor) ([]ocispec.Descriptor, error) {
		return []ocispec.Descriptor{
			{MediaType: images.MediaTypeDockerSchema2Layer, Digest: "test:1"},
			{MediaType: images.MediaTypeDockerSchema2LayerForeign, Digest: "test:2"},
			{MediaType: images.MediaTypeDockerSchema2LayerForeignGzip, Digest: "test:3"},
			{MediaType: ocispec.MediaTypeImageLayerNonDistributable, Digest: "test:4"},
			{MediaType: ocispec.MediaTypeImageLayerNonDistributableGzip, Digest: "test:5"},
			{MediaType: ocispec.MediaTypeImageLayerNonDistributableZstd, Digest: "test:6"},
		}, nil
	}))(ctx, ocispec.Descriptor{MediaType: images.MediaTypeDockerSchema2Manifest})
	if err != nil {
		t.Fatal(err)
	}

	if len(out) != 1 {
		t.Fatalf("unexpected number of descriptors returned: %d", len(out))
	}
	if out[0].Digest != "test:1" {
		t.Fatalf("unexpected digest returned: %s", out[0].Digest)
	}

	dir := t.TempDir()
	cs, err := local.NewLabeledStore(dir, newMemoryLabelStore())
	if err != nil {
		t.Fatal(err)
	}

	write := func(i any, ref string) digest.Digest {
		t.Helper()

		data, err := json.Marshal(i)
		if err != nil {
			t.Fatal(err)
		}

		w, err := cs.Writer(ctx, content.WithRef(ref))
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()

		dgst := digest.SHA256.FromBytes(data)

		n, err := w.Write(data)
		if err != nil {
			t.Fatal(err)
		}

		if err := w.Commit(ctx, int64(n), dgst); err != nil {
			t.Fatal(err)
		}

		return dgst
	}

	configDigest := write(ocispec.ImageConfig{}, "config")

	manifest := ocispec.Manifest{
		Config:    ocispec.Descriptor{Digest: configDigest, MediaType: ocispec.MediaTypeImageConfig},
		MediaType: ocispec.MediaTypeImageManifest,
		Layers: []ocispec.Descriptor{
			{MediaType: images.MediaTypeDockerSchema2Layer, Digest: "test:1"},
			{MediaType: images.MediaTypeDockerSchema2LayerForeign, Digest: "test:2"},
			{MediaType: images.MediaTypeDockerSchema2LayerForeignGzip, Digest: "test:3"},
			{MediaType: ocispec.MediaTypeImageLayerNonDistributable, Digest: "test:4"},
			{MediaType: ocispec.MediaTypeImageLayerNonDistributableGzip, Digest: "test:5"},
			{MediaType: ocispec.MediaTypeImageLayerNonDistributableZstd, Digest: "test:6"},
		},
	}

	manifestDigest := write(manifest, "manifest")

	out, err = SkipNonDistributableBlobs(images.ChildrenHandler(cs))(ctx, ocispec.Descriptor{MediaType: manifest.MediaType, Digest: manifestDigest})
	if err != nil {
		t.Fatal(err)
	}

	if len(out) != 2 {
		t.Fatalf("unexpected number of descriptors returned: %v", out)
	}

	if out[0].Digest != configDigest {
		t.Fatalf("unexpected digest returned: %v", out[0])
	}
	if out[1].Digest != manifest.Layers[0].Digest {
		t.Fatalf("unexpected digest returned: %v", out[1])
	}
}

type memoryLabelStore struct {
	l      sync.Mutex
	labels map[digest.Digest]map[string]string
}

func newMemoryLabelStore() local.LabelStore {
	return &memoryLabelStore{
		labels: map[digest.Digest]map[string]string{},
	}
}

func (mls *memoryLabelStore) Get(d digest.Digest) (map[string]string, error) {
	mls.l.Lock()
	labels := mls.labels[d]
	mls.l.Unlock()

	return labels, nil
}

func (mls *memoryLabelStore) Set(d digest.Digest, labels map[string]string) error {
	mls.l.Lock()
	mls.labels[d] = labels
	mls.l.Unlock()

	return nil
}

func (mls *memoryLabelStore) Update(d digest.Digest, update map[string]string) (map[string]string, error) {
	mls.l.Lock()
	labels, ok := mls.labels[d]
	if !ok {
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
	mls.l.Unlock()

	return labels, nil
}

func TestFetchSizeValidation(t *testing.T) {
	ctx := t.Context()
	cs, err := local.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	payload := bytes.Repeat([]byte("A"), 121)
	dgst := digest.FromBytes(payload)

	for _, tc := range []struct {
		name string
		size int64
	}{
		{name: "zero size", size: 0},
		{name: "negative size -1", size: -1},
		{name: "negative size -100", size: -100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			fetcher := FetcherFunc(func(context.Context, ocispec.Descriptor) (io.ReadCloser, error) {
				called = true
				return io.NopCloser(bytes.NewReader(payload)), nil
			})
			desc := ocispec.Descriptor{
				MediaType: ocispec.MediaTypeImageLayer,
				Digest:    dgst,
				Size:      tc.size,
			}
			err := Fetch(ctx, cs, fetcher, desc)
			if !errors.Is(err, errdefs.ErrInvalidArgument) {
				t.Fatalf("expected ErrInvalidArgument, got %v", err)
			}
			if called {
				t.Fatal("fetcher should not be called when descriptor size is non-positive")
			}
		})
	}

	t.Run("oversized stream fails before commit", func(t *testing.T) {
		var bytesServed int64
		fetcher := FetcherFunc(func(context.Context, ocispec.Descriptor) (io.ReadCloser, error) {
			return io.NopCloser(readerFunc(func(p []byte) (int, error) {
				for i := range p {
					p[i] = 'A'
				}
				bytesServed += int64(len(p))
				return len(p), nil
			})), nil
		})
		desc := ocispec.Descriptor{
			MediaType: ocispec.MediaTypeImageLayer,
			Digest:    dgst,
			Size:      int64(len(payload)),
		}
		err := Fetch(ctx, cs, fetcher, desc)
		if !errors.Is(err, errdefs.ErrFailedPrecondition) {
			t.Fatalf("expected ErrFailedPrecondition, got %v", err)
		}
		if bytesServed != int64(len(payload))+1 {
			t.Fatalf("expected %d bytes read from stream, got %d", len(payload)+1, bytesServed)
		}
		if _, err := cs.Info(ctx, dgst); !errors.Is(err, errdefs.ErrNotFound) {
			t.Fatalf("expected blob not to be committed, got %v", err)
		}
	})
}

func TestPushSizeValidation(t *testing.T) {
	ctx := t.Context()

	for _, tc := range []struct {
		name string
		size int64
	}{
		{name: "negative size -1", size: -1},
		{name: "negative size -100", size: -100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			desc := ocispec.Descriptor{
				MediaType: ocispec.MediaTypeImageLayer,
				Digest:    digest.FromString("test"),
				Size:      tc.size,
			}

			err := push(ctx, nil, nil, desc)
			if !errors.Is(err, errdefs.ErrInvalidArgument) {
				t.Fatalf("expected ErrInvalidArgument, got %v", err)
			}
		})
	}
}

func TestFetchAbortsIngestOnFailedPrecondition(t *testing.T) {
	ctx := t.Context()
	goodPayload := []byte("valid-layer-payload")
	badPayload := []byte("wrong-layer-payload")
	dgst := digest.FromBytes(goodPayload)
	desc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageLayer,
		Digest:    dgst,
		Size:      int64(len(goodPayload)),
	}

	t.Run("digest mismatch during copy", func(t *testing.T) {
		cs, err := local.NewStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}

		attempts := 0
		fetcher := FetcherFunc(func(context.Context, ocispec.Descriptor) (io.ReadCloser, error) {
			attempts++
			if attempts == 1 {
				return io.NopCloser(bytes.NewReader(badPayload)), nil
			}
			return io.NopCloser(bytes.NewReader(goodPayload)), nil
		})

		err = Fetch(ctx, cs, fetcher, desc)
		if !errors.Is(err, errdefs.ErrFailedPrecondition) {
			t.Fatalf("expected ErrFailedPrecondition on first fetch, got %v", err)
		}

		statuses, err := cs.ListStatuses(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(statuses) != 0 {
			t.Fatalf("expected ingest to be aborted, got active statuses: %+v", statuses)
		}

		if err := Fetch(ctx, cs, fetcher, desc); err != nil {
			t.Fatalf("expected second fetch to succeed, got %v", err)
		}
		if attempts != 2 {
			t.Fatalf("expected fetcher to be called twice, got %d", attempts)
		}
		if _, err := cs.Info(ctx, dgst); err != nil {
			t.Fatalf("expected blob to be committed, got %v", err)
		}
	})

	t.Run("digest mismatch on existing full-size ingest", func(t *testing.T) {
		cs, err := local.NewStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}

		ref := MakeRefKey(ctx, desc)
		w, err := content.OpenWriter(ctx, cs, content.WithRef(ref), content.WithDescriptor(desc))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(badPayload); err != nil {
			w.Close()
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}

		attempts := 0
		fetcher := FetcherFunc(func(context.Context, ocispec.Descriptor) (io.ReadCloser, error) {
			attempts++
			return io.NopCloser(bytes.NewReader(goodPayload)), nil
		})

		err = Fetch(ctx, cs, fetcher, desc)
		if !errors.Is(err, errdefs.ErrFailedPrecondition) {
			t.Fatalf("expected ErrFailedPrecondition on first fetch, got %v", err)
		}
		if attempts != 0 {
			t.Fatalf("expected fetcher not to be called when ingest is already full size, got %d", attempts)
		}

		statuses, err := cs.ListStatuses(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(statuses) != 0 {
			t.Fatalf("expected ingest to be aborted, got active statuses: %+v", statuses)
		}

		if err := Fetch(ctx, cs, fetcher, desc); err != nil {
			t.Fatalf("expected second fetch to succeed, got %v", err)
		}
		if attempts != 1 {
			t.Fatalf("expected fetcher to be called once on retry, got %d", attempts)
		}
		if _, err := cs.Info(ctx, dgst); err != nil {
			t.Fatalf("expected blob to be committed, got %v", err)
		}
	})

	t.Run("oversized stream resets ingest for retry", func(t *testing.T) {
		cs, err := local.NewStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}

		oversized := append(append([]byte{}, goodPayload...), []byte("extra")...)
		attempts := 0
		fetcher := FetcherFunc(func(context.Context, ocispec.Descriptor) (io.ReadCloser, error) {
			attempts++
			if attempts == 1 {
				return io.NopCloser(bytes.NewReader(oversized)), nil
			}
			return io.NopCloser(bytes.NewReader(goodPayload)), nil
		})

		err = Fetch(ctx, cs, fetcher, desc)
		if !errors.Is(err, errdefs.ErrFailedPrecondition) {
			t.Fatalf("expected ErrFailedPrecondition on oversized fetch, got %v", err)
		}

		if err := Fetch(ctx, cs, fetcher, desc); err != nil {
			t.Fatalf("expected retry after oversized fetch to succeed, got %v", err)
		}
		if attempts != 2 {
			t.Fatalf("expected fetcher to be called twice, got %d", attempts)
		}
		if _, err := cs.Info(ctx, dgst); err != nil {
			t.Fatalf("expected blob to be committed, got %v", err)
		}
	})

	t.Run("existing oversized ingest resets before seek", func(t *testing.T) {
		cs, err := local.NewStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}

		ref := MakeRefKey(ctx, desc)
		w, err := content.OpenWriter(ctx, cs, content.WithRef(ref), content.WithDescriptor(desc))
		if err != nil {
			t.Fatal(err)
		}
		oversized := append(append([]byte{}, goodPayload...), []byte("extra")...)
		if _, err := w.Write(oversized); err != nil {
			w.Close()
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}

		// Return a non-seekable reader with the shorter, valid payload.
		fetcher := FetcherFunc(func(context.Context, ocispec.Descriptor) (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewBuffer(goodPayload)), nil
		})

		err = Fetch(ctx, cs, fetcher, desc)
		if !errors.Is(err, errdefs.ErrFailedPrecondition) {
			t.Fatalf("expected ErrFailedPrecondition for oversized ingest, got %v", err)
		}

		if err := Fetch(ctx, cs, fetcher, desc); err != nil {
			t.Fatalf("expected retry after resetting oversized ingest to succeed, got %v", err)
		}
		if _, err := cs.Info(ctx, dgst); err != nil {
			t.Fatalf("expected blob to be committed, got %v", err)
		}
	})
}

type readerFunc func(p []byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }
