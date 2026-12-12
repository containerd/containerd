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
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/plugins/content/local"
	"github.com/containerd/errdefs"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/sync/semaphore"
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

type readerFunc func(p []byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

type memoryProvider struct {
	mu     sync.Mutex
	blobs  map[digest.Digest][]byte
	onRead func(ctx context.Context, desc ocispec.Descriptor, attempt int) ([]byte, error)
	reads  map[digest.Digest]int
}

func newMemoryProvider() *memoryProvider {
	return &memoryProvider{
		blobs: map[digest.Digest][]byte{},
		reads: map[digest.Digest]int{},
	}
}

func (p *memoryProvider) putJSON(t *testing.T, mediaType string, v any) ocispec.Descriptor {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return p.putBytes(mediaType, data)
}

func (p *memoryProvider) putBytes(mediaType string, data []byte) ocispec.Descriptor {
	dgst := digest.FromBytes(data)
	p.mu.Lock()
	p.blobs[dgst] = data
	p.mu.Unlock()
	return ocispec.Descriptor{
		MediaType: mediaType,
		Digest:    dgst,
		Size:      int64(len(data)),
	}
}

func (p *memoryProvider) putRaw(dgst digest.Digest, mediaType string, data []byte) ocispec.Descriptor {
	p.mu.Lock()
	p.blobs[dgst] = data
	p.mu.Unlock()
	return ocispec.Descriptor{
		MediaType: mediaType,
		Digest:    dgst,
		Size:      int64(len(data)),
	}
}

func (p *memoryProvider) ReaderAt(ctx context.Context, desc ocispec.Descriptor) (content.ReaderAt, error) {
	p.mu.Lock()
	p.reads[desc.Digest]++
	attempt := p.reads[desc.Digest]
	onRead := p.onRead
	data, ok := p.blobs[desc.Digest]
	p.mu.Unlock()

	if onRead != nil {
		override, err := onRead(ctx, desc, attempt)
		if err != nil {
			return nil, err
		}
		if override != nil {
			data = override
			ok = true
		}
	}
	if !ok {
		return nil, fmt.Errorf("blob %s: %w", desc.Digest, errdefs.ErrNotFound)
	}
	return &bytesReaderAt{Reader: bytes.NewReader(data), size: int64(len(data))}, nil
}

type bytesReaderAt struct {
	*bytes.Reader
	size int64
}

func (b *bytesReaderAt) Close() error { return nil }
func (b *bytesReaderAt) Size() int64  { return b.size }

type strictSubjectPusher struct {
	mu          sync.Mutex
	pushed      map[digest.Digest]int
	preexisting map[digest.Digest]struct{}
	order       []digest.Digest
	strictCheck bool
	onPushStart func(ctx context.Context, desc ocispec.Descriptor) error
	onCommit    func(ctx context.Context, desc ocispec.Descriptor, body []byte) error
}

func newStrictSubjectPusher(strictCheck bool) *strictSubjectPusher {
	return &strictSubjectPusher{
		pushed:      map[digest.Digest]int{},
		preexisting: map[digest.Digest]struct{}{},
		strictCheck: strictCheck,
	}
}

func (p *strictSubjectPusher) hasLocked(dgst digest.Digest) bool {
	if p.pushed[dgst] > 0 {
		return true
	}
	_, ok := p.preexisting[dgst]
	return ok
}

func (p *strictSubjectPusher) Push(ctx context.Context, desc ocispec.Descriptor) (content.Writer, error) {
	if p.onPushStart != nil {
		if err := p.onPushStart(ctx, desc); err != nil {
			return nil, err
		}
	}
	return &strictSubjectWriter{
		pusher: p,
		desc:   desc,
	}, nil
}

func (p *strictSubjectPusher) pushIndex(dgst digest.Digest) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Index(p.order, dgst)
}

func (p *strictSubjectPusher) pushCount(dgst digest.Digest) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pushed[dgst]
}

type strictSubjectWriter struct {
	pusher *strictSubjectPusher
	desc   ocispec.Descriptor
	buf    bytes.Buffer
}

func (w *strictSubjectWriter) Write(p []byte) (int, error) {
	return w.buf.Write(p)
}

func (w *strictSubjectWriter) Close() error { return nil }

func (w *strictSubjectWriter) Digest() digest.Digest {
	return digest.FromBytes(w.buf.Bytes())
}

func (w *strictSubjectWriter) Commit(ctx context.Context, size int64, expected digest.Digest, opts ...content.Opt) error {
	body := w.buf.Bytes()
	if w.pusher.onCommit != nil {
		if err := w.pusher.onCommit(ctx, w.desc, body); err != nil {
			return err
		}
	}

	w.pusher.mu.Lock()
	defer w.pusher.mu.Unlock()

	if w.pusher.strictCheck && (images.IsManifestType(w.desc.MediaType) || images.IsIndexType(w.desc.MediaType)) {
		var doc struct {
			Subject   *ocispec.Descriptor  `json:"subject"`
			Manifests []ocispec.Descriptor `json:"manifests"`
		}
		if err := json.Unmarshal(body, &doc); err != nil {
			return fmt.Errorf("invalid manifest json for %s: %w", w.desc.Digest, err)
		}
		if doc.Subject != nil && doc.Subject.Digest != "" && !w.pusher.hasLocked(doc.Subject.Digest) {
			return fmt.Errorf("unknown: blob unknown to registry - subject %s missing before %s", doc.Subject.Digest, w.desc.Digest)
		}
		if images.IsIndexType(w.desc.MediaType) {
			for _, child := range doc.Manifests {
				if !w.pusher.hasLocked(child.Digest) {
					return fmt.Errorf("unexpected status 400 Bad Request: child %s missing before index %s", child.Digest, w.desc.Digest)
				}
			}
		}
	}

	w.pusher.pushed[w.desc.Digest]++
	w.pusher.order = append(w.pusher.order, w.desc.Digest)
	return nil
}

func (w *strictSubjectWriter) Status() (content.Status, error) {
	return content.Status{
		Ref:    w.desc.Digest.String(),
		Offset: int64(w.buf.Len()),
	}, nil
}

func (w *strictSubjectWriter) Truncate(size int64) error {
	w.buf.Reset()
	return nil
}

func makeImageManifest(t *testing.T, store *memoryProvider, name string, subject *ocispec.Descriptor) ocispec.Descriptor {
	t.Helper()
	cfg := store.putJSON(t, ocispec.MediaTypeImageConfig, map[string]string{"name": name})
	layer := store.putBytes(ocispec.MediaTypeImageLayer, []byte("layer-"+name))
	mfst := ocispec.Manifest{
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    cfg,
		Layers:    []ocispec.Descriptor{layer},
		Subject:   subject,
	}
	return store.putJSON(t, ocispec.MediaTypeImageManifest, mfst)
}

func TestPushContentSubjectOrder(t *testing.T) {
	t.Run("attestation listed before image manifest", func(t *testing.T) {
		ctx := t.Context()
		store := newMemoryProvider()

		imgDesc := makeImageManifest(t, store, "linux-amd64", nil)
		attestDesc := makeImageManifest(t, store, "attestation-amd64", &imgDesc)
		indexDesc := store.putJSON(t, ocispec.MediaTypeImageIndex, ocispec.Index{
			MediaType: ocispec.MediaTypeImageIndex,
			Manifests: []ocispec.Descriptor{attestDesc, imgDesc},
		})

		pusher := newStrictSubjectPusher(true)
		err := PushContent(ctx, pusher, indexDesc, store, semaphore.NewWeighted(1), nil, nil)
		if err != nil {
			t.Fatalf("PushContent failed: %v", err)
		}

		imgPos := pusher.pushIndex(imgDesc.Digest)
		attestPos := pusher.pushIndex(attestDesc.Digest)
		idxPos := pusher.pushIndex(indexDesc.Digest)
		if imgPos < 0 || attestPos < 0 || idxPos < 0 {
			t.Fatalf("expected all descriptors pushed, got positions img=%d attest=%d idx=%d", imgPos, attestPos, idxPos)
		}
		if !(imgPos < attestPos && attestPos < idxPos) {
			t.Fatalf("expected push order img < attest < index, got img=%d attest=%d idx=%d", imgPos, attestPos, idxPos)
		}
	})

	t.Run("multi-platform manifests push concurrently before attestation wave", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		store := newMemoryProvider()
		amd64Img := makeImageManifest(t, store, "linux-amd64", nil)
		arm64Img := makeImageManifest(t, store, "linux-arm64", nil)
		amd64Attest := makeImageManifest(t, store, "attest-amd64", &amd64Img)
		arm64Attest := makeImageManifest(t, store, "attest-arm64", &arm64Img)
		indexDesc := store.putJSON(t, ocispec.MediaTypeImageIndex, ocispec.Index{
			MediaType: ocispec.MediaTypeImageIndex,
			Manifests: []ocispec.Descriptor{amd64Attest, arm64Attest, amd64Img, arm64Img},
		})

		// Barrier proving both platform image manifests enter Push concurrently
		// in Wave 0 rather than being serialized.
		var barrierMu sync.Mutex
		arrived := 0
		release := make(chan struct{})

		pusher := newStrictSubjectPusher(true)
		pusher.onPushStart = func(ctx context.Context, desc ocispec.Descriptor) error {
			if desc.Digest != amd64Img.Digest && desc.Digest != arm64Img.Digest {
				return nil
			}
			barrierMu.Lock()
			arrived++
			if arrived == 2 {
				close(release)
			}
			barrierMu.Unlock()

			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return fmt.Errorf("expected platform manifests to push concurrently: %w", ctx.Err())
			}
		}

		err := PushContent(ctx, pusher, indexDesc, store, semaphore.NewWeighted(4), nil, nil)
		if err != nil {
			t.Fatalf("PushContent failed: %v", err)
		}

		if pusher.pushIndex(amd64Img.Digest) >= pusher.pushIndex(amd64Attest.Digest) {
			t.Fatalf("amd64 image must be pushed before amd64 attestation")
		}
		if pusher.pushIndex(arm64Img.Digest) >= pusher.pushIndex(arm64Attest.Digest) {
			t.Fatalf("arm64 image must be pushed before arm64 attestation")
		}
		idxPos := pusher.pushIndex(indexDesc.Digest)
		for _, d := range []ocispec.Descriptor{amd64Img, arm64Img, amd64Attest, arm64Attest} {
			if pusher.pushIndex(d.Digest) >= idxPos {
				t.Fatalf("descriptor %s must be pushed before index", d.Digest)
			}
		}
	})

	t.Run("chained referrers and multiple referrers to same subject", func(t *testing.T) {
		ctx := t.Context()
		store := newMemoryProvider()

		a := makeImageManifest(t, store, "a", nil)
		b := makeImageManifest(t, store, "b", &a)
		c := makeImageManifest(t, store, "c", &b)
		d := makeImageManifest(t, store, "d", &a)
		indexDesc := store.putJSON(t, ocispec.MediaTypeImageIndex, ocispec.Index{
			MediaType: ocispec.MediaTypeImageIndex,
			Manifests: []ocispec.Descriptor{c, b, d, a},
		})

		pusher := newStrictSubjectPusher(true)
		if err := PushContent(ctx, pusher, indexDesc, store, semaphore.NewWeighted(1), nil, nil); err != nil {
			t.Fatalf("PushContent failed: %v", err)
		}

		if !(pusher.pushIndex(a.Digest) < pusher.pushIndex(b.Digest) && pusher.pushIndex(b.Digest) < pusher.pushIndex(c.Digest)) {
			t.Fatalf("expected chain order a < b < c, got a=%d b=%d c=%d",
				pusher.pushIndex(a.Digest), pusher.pushIndex(b.Digest), pusher.pushIndex(c.Digest))
		}
		if pusher.pushIndex(a.Digest) >= pusher.pushIndex(d.Digest) {
			t.Fatalf("expected a < d, got a=%d d=%d", pusher.pushIndex(a.Digest), pusher.pushIndex(d.Digest))
		}
		if pusher.pushIndex(c.Digest) >= pusher.pushIndex(indexDesc.Digest) || pusher.pushIndex(d.Digest) >= pusher.pushIndex(indexDesc.Digest) {
			t.Fatalf("expected index pushed last")
		}
	})

	t.Run("external subject not in push set", func(t *testing.T) {
		ctx := t.Context()
		store := newMemoryProvider()

		externalSubject := ocispec.Descriptor{
			MediaType: ocispec.MediaTypeImageManifest,
			Digest:    digest.FromString("preexisting-remote-manifest"),
			Size:      123,
		}
		refDesc := makeImageManifest(t, store, "referrer-to-external", &externalSubject)
		indexDesc := store.putJSON(t, ocispec.MediaTypeImageIndex, ocispec.Index{
			MediaType: ocispec.MediaTypeImageIndex,
			Manifests: []ocispec.Descriptor{refDesc},
		})

		pusher := newStrictSubjectPusher(true)
		pusher.preexisting[externalSubject.Digest] = struct{}{}

		if err := PushContent(ctx, pusher, indexDesc, store, semaphore.NewWeighted(1), nil, nil); err != nil {
			t.Fatalf("PushContent failed: %v", err)
		}
		if pusher.pushIndex(refDesc.Digest) < 0 || pusher.pushIndex(refDesc.Digest) >= pusher.pushIndex(indexDesc.Digest) {
			t.Fatalf("expected ref pushed before index")
		}
	})

	t.Run("duplicate descriptors with same digest are preserved", func(t *testing.T) {
		ctx := t.Context()
		store := newMemoryProvider()

		img := makeImageManifest(t, store, "dup-img", nil)
		imgCopy1 := img
		imgCopy1.Annotations = map[string]string{"copy": "1"}
		imgCopy2 := img
		imgCopy2.Annotations = map[string]string{"copy": "2"}
		attest := makeImageManifest(t, store, "dup-attest", &img)

		indexDesc := store.putJSON(t, ocispec.MediaTypeImageIndex, ocispec.Index{
			MediaType: ocispec.MediaTypeImageIndex,
			Manifests: []ocispec.Descriptor{attest, imgCopy1, imgCopy2},
		})

		pusher := newStrictSubjectPusher(true)
		if err := PushContent(ctx, pusher, indexDesc, store, semaphore.NewWeighted(1), nil, nil); err != nil {
			t.Fatalf("PushContent failed: %v", err)
		}
		if got := pusher.pushCount(img.Digest); got != 2 {
			t.Fatalf("expected duplicate image descriptor to be pushed twice, got %d", got)
		}
		if got := pusher.pushCount(attest.Digest); got != 1 {
			t.Fatalf("expected attestation pushed once, got %d", got)
		}
		if pusher.pushIndex(img.Digest) >= pusher.pushIndex(attest.Digest) {
			t.Fatalf("expected image pushed before attestation")
		}
	})

	t.Run("index with subject referencing another index", func(t *testing.T) {
		ctx := t.Context()
		store := newMemoryProvider()

		m1 := makeImageManifest(t, store, "idx1-m1", nil)
		m2 := makeImageManifest(t, store, "idx2-m2", nil)

		subIdx1 := store.putJSON(t, ocispec.MediaTypeImageIndex, ocispec.Index{
			MediaType: ocispec.MediaTypeImageIndex,
			Manifests: []ocispec.Descriptor{m1},
		})
		subIdx2 := store.putJSON(t, ocispec.MediaTypeImageIndex, ocispec.Index{
			MediaType: ocispec.MediaTypeImageIndex,
			Manifests: []ocispec.Descriptor{m2},
			Subject:   &subIdx1,
		})
		midIdx := store.putJSON(t, ocispec.MediaTypeImageIndex, ocispec.Index{
			MediaType: ocispec.MediaTypeImageIndex,
			Manifests: []ocispec.Descriptor{subIdx2},
		})
		rootIdx := store.putJSON(t, ocispec.MediaTypeImageIndex, ocispec.Index{
			MediaType: ocispec.MediaTypeImageIndex,
			Manifests: []ocispec.Descriptor{midIdx, subIdx1},
		})

		pusher := newStrictSubjectPusher(true)
		if err := PushContent(ctx, pusher, rootIdx, store, semaphore.NewWeighted(1), nil, nil); err != nil {
			t.Fatalf("PushContent failed: %v", err)
		}

		pSub1 := pusher.pushIndex(subIdx1.Digest)
		pSub2 := pusher.pushIndex(subIdx2.Digest)
		pMid := pusher.pushIndex(midIdx.Digest)
		pRoot := pusher.pushIndex(rootIdx.Digest)
		if !(pSub1 < pSub2 && pSub2 < pMid && pMid < pRoot) {
			t.Fatalf("expected subIdx1 < subIdx2 < midIdx < rootIdx, got %d, %d, %d, %d", pSub1, pSub2, pMid, pRoot)
		}
	})

	t.Run("manifest with subject referencing an index", func(t *testing.T) {
		ctx := t.Context()
		store := newMemoryProvider()

		img := makeImageManifest(t, store, "inner-img", nil)
		innerIdx := store.putJSON(t, ocispec.MediaTypeImageIndex, ocispec.Index{
			MediaType: ocispec.MediaTypeImageIndex,
			Manifests: []ocispec.Descriptor{img},
		})
		attestForIdx := makeImageManifest(t, store, "attest-for-index", &innerIdx)
		outerIdx := store.putJSON(t, ocispec.MediaTypeImageIndex, ocispec.Index{
			MediaType: ocispec.MediaTypeImageIndex,
			Manifests: []ocispec.Descriptor{attestForIdx, innerIdx},
		})

		pusher := newStrictSubjectPusher(true)
		if err := PushContent(ctx, pusher, outerIdx, store, semaphore.NewWeighted(1), nil, nil); err != nil {
			t.Fatalf("PushContent failed: %v", err)
		}

		pImg := pusher.pushIndex(img.Digest)
		pInner := pusher.pushIndex(innerIdx.Digest)
		pAttest := pusher.pushIndex(attestForIdx.Digest)
		pOuter := pusher.pushIndex(outerIdx.Digest)
		if !(pImg < pInner && pInner < pAttest && pAttest < pOuter) {
			t.Fatalf("expected img < innerIdx < attestForIdx < outerIdx, got %d, %d, %d, %d", pImg, pInner, pAttest, pOuter)
		}
	})

	t.Run("missing blob on second read surfaces pushHandler error", func(t *testing.T) {
		ctx := t.Context()
		store := newMemoryProvider()

		m1 := makeImageManifest(t, store, "m1", nil)
		m2 := makeImageManifest(t, store, "m2", nil)
		indexDesc := store.putJSON(t, ocispec.MediaTypeImageIndex, ocispec.Index{
			MediaType: ocispec.MediaTypeImageIndex,
			Manifests: []ocispec.Descriptor{m1, m2},
		})

		store.onRead = func(ctx context.Context, desc ocispec.Descriptor, attempt int) ([]byte, error) {
			// Succeed on first read (ChildrenHandler), fail thereafter so
			// ordering tolerates the missing blob and pushHandler reports it.
			if desc.Digest == m2.Digest && attempt >= 2 {
				return nil, fmt.Errorf("vanished blob %s: %w", desc.Digest, errdefs.ErrNotFound)
			}
			return nil, nil
		}

		pusher := newStrictSubjectPusher(false)
		err := PushContent(ctx, pusher, indexDesc, store, semaphore.NewWeighted(1), nil, nil)
		if !errors.Is(err, errdefs.ErrNotFound) {
			t.Fatalf("expected ErrNotFound from pushHandler, got %v", err)
		}
		if pusher.pushCount(m1.Digest) != 1 {
			t.Fatalf("expected m1 to still be attempted by pushHandler, got %d", pusher.pushCount(m1.Digest))
		}
	})

	t.Run("index 400 Bad Request error message is preserved", func(t *testing.T) {
		ctx := t.Context()
		store := newMemoryProvider()

		m1 := makeImageManifest(t, store, "m1", nil)
		indexDesc := store.putJSON(t, ocispec.MediaTypeImageIndex, ocispec.Index{
			MediaType: ocispec.MediaTypeImageIndex,
			Manifests: []ocispec.Descriptor{m1},
		})

		pusher := newStrictSubjectPusher(false)
		pusher.onCommit = func(ctx context.Context, desc ocispec.Descriptor, body []byte) error {
			if desc.Digest == indexDesc.Digest {
				return errors.New("unexpected status from PUT request: 400 Bad Request")
			}
			return nil
		}

		err := PushContent(ctx, pusher, indexDesc, store, semaphore.NewWeighted(1), nil, nil)
		if err == nil || !strings.Contains(err.Error(), "manifest list/index references to blobs and/or manifests are missing in your target registry") {
			t.Fatalf("expected wrapped 400 Bad Request index error, got %v", err)
		}
	})
}

func TestOrderPushDescriptors(t *testing.T) {
	flatten := func(waves [][]ocispec.Descriptor) []ocispec.Descriptor {
		var out []ocispec.Descriptor
		for _, w := range waves {
			out = append(out, w...)
		}
		return out
	}

	t.Run("self-referencing subject does not deadlock or drop descriptors", func(t *testing.T) {
		ctx := t.Context()
		store := newMemoryProvider()

		selfDigest := digest.FromString("self-ref-manifest")
		selfPayload, err := json.Marshal(ocispec.Manifest{
			MediaType: ocispec.MediaTypeImageManifest,
			Subject: &ocispec.Descriptor{
				MediaType: ocispec.MediaTypeImageManifest,
				Digest:    selfDigest,
				Size:      1,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		selfDesc := store.putRaw(selfDigest, ocispec.MediaTypeImageManifest, selfPayload)
		idxDesc := store.putJSON(t, ocispec.MediaTypeImageIndex, ocispec.Index{
			MediaType: ocispec.MediaTypeImageIndex,
			Manifests: []ocispec.Descriptor{selfDesc},
		})

		waves, err := orderPushDescriptors(ctx, store, []ocispec.Descriptor{selfDesc}, []ocispec.Descriptor{idxDesc})
		if err != nil {
			t.Fatalf("orderPushDescriptors failed: %v", err)
		}
		if len(waves) != 2 || len(waves[0]) != 1 || waves[0][0].Digest != selfDesc.Digest || len(waves[1]) != 1 || waves[1][0].Digest != idxDesc.Digest {
			t.Fatalf("unexpected waves: %+v", waves)
		}
	})

	t.Run("cyclic subjects terminate deterministically and keep parent index last", func(t *testing.T) {
		ctx := t.Context()
		store := newMemoryProvider()

		dgstA := digest.FromString("cycle-a")
		dgstB := digest.FromString("cycle-b")
		payloadA, err := json.Marshal(ocispec.Manifest{
			MediaType: ocispec.MediaTypeImageManifest,
			Subject:   &ocispec.Descriptor{MediaType: ocispec.MediaTypeImageManifest, Digest: dgstB},
		})
		if err != nil {
			t.Fatal(err)
		}
		payloadB, err := json.Marshal(ocispec.Manifest{
			MediaType: ocispec.MediaTypeImageManifest,
			Subject:   &ocispec.Descriptor{MediaType: ocispec.MediaTypeImageManifest, Digest: dgstA},
		})
		if err != nil {
			t.Fatal(err)
		}
		descA := store.putRaw(dgstA, ocispec.MediaTypeImageManifest, payloadA)
		descB := store.putRaw(dgstB, ocispec.MediaTypeImageManifest, payloadB)
		descOK := makeImageManifest(t, store, "unrelated-ok", nil)
		idxDesc := store.putJSON(t, ocispec.MediaTypeImageIndex, ocispec.Index{
			MediaType: ocispec.MediaTypeImageIndex,
			Manifests: []ocispec.Descriptor{descA, descB, descOK},
		})

		waves, err := orderPushDescriptors(ctx, store, []ocispec.Descriptor{descA, descB, descOK}, []ocispec.Descriptor{idxDesc})
		if err != nil {
			t.Fatalf("orderPushDescriptors failed: %v", err)
		}

		all := flatten(waves)
		if len(all) != 4 {
			t.Fatalf("expected 4 descriptors, got %d: %+v", len(all), all)
		}
		if waves[0][0].Digest != descOK.Digest {
			t.Fatalf("expected unrelated manifest in Wave 0, got %+v", waves[0])
		}
		lastWave := waves[len(waves)-1]
		if len(lastWave) != 1 || lastWave[0].Digest != idxDesc.Digest {
			t.Fatalf("expected parent index alone in final wave, got %+v", lastWave)
		}
	})

	t.Run("bad JSON and missing blobs are tolerated without dropping descriptors", func(t *testing.T) {
		ctx := t.Context()
		store := newMemoryProvider()

		badJSON := store.putBytes(ocispec.MediaTypeImageManifest, []byte("{not-json"))
		missing := ocispec.Descriptor{
			MediaType: ocispec.MediaTypeImageManifest,
			Digest:    digest.FromString("missing-blob"),
			Size:      42,
		}
		badIdx := store.putBytes(ocispec.MediaTypeImageIndex, []byte("not-json-index"))

		waves, err := orderPushDescriptors(ctx, store, []ocispec.Descriptor{badJSON, missing}, []ocispec.Descriptor{badIdx})
		if err != nil {
			t.Fatalf("expected nil error on bad JSON/missing blob, got %v", err)
		}
		all := flatten(waves)
		if len(all) != 3 {
			t.Fatalf("expected 3 descriptors preserved, got %d", len(all))
		}
		// Unparseable index falls back to waiting for manifests.
		if len(waves) != 2 || len(waves[0]) != 2 || len(waves[1]) != 1 || waves[1][0].Digest != badIdx.Digest {
			t.Fatalf("expected manifests in wave 0 and unparseable index in wave 1, got %+v", waves)
		}
	})

	t.Run("duplicate descriptors preserve exact annotations and count", func(t *testing.T) {
		ctx := t.Context()
		store := newMemoryProvider()

		img := makeImageManifest(t, store, "dup", nil)
		d1 := img
		d1.Annotations = map[string]string{"id": "1"}
		d2 := img
		d2.Annotations = map[string]string{"id": "2"}
		attest := makeImageManifest(t, store, "attest", &img)

		waves, err := orderPushDescriptors(ctx, store, []ocispec.Descriptor{attest, d1, d2}, nil)
		if err != nil {
			t.Fatalf("orderPushDescriptors failed: %v", err)
		}
		if len(waves) != 2 {
			t.Fatalf("expected 2 waves, got %d: %+v", len(waves), waves)
		}
		if len(waves[0]) != 2 || waves[0][0].Annotations["id"] != "1" || waves[0][1].Annotations["id"] != "2" {
			t.Fatalf("expected both duplicate image descriptors in wave 0, got %+v", waves[0])
		}
		if len(waves[1]) != 1 || waves[1][0].Digest != attest.Digest {
			t.Fatalf("expected attestation in wave 1, got %+v", waves[1])
		}
	})

	t.Run("canceled context returns error immediately", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		store := newMemoryProvider()
		m1 := makeImageManifest(t, store, "m1", nil)
		m2 := makeImageManifest(t, store, "m2", nil)

		_, err := orderPushDescriptors(ctx, store, []ocispec.Descriptor{m1, m2}, nil)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	})
}
