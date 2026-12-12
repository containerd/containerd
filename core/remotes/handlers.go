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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/pkg/labels"
	"github.com/containerd/errdefs"
	"github.com/containerd/log"
	"github.com/containerd/platforms"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/sync/semaphore"
)

type refKeyPrefix struct{}

// WithMediaTypeKeyPrefix adds a custom key prefix for a media type which is used when storing
// data in the content store from the FetchHandler.
//
// Used in `MakeRefKey` to determine what the key prefix should be.
func WithMediaTypeKeyPrefix(ctx context.Context, mediaType, prefix string) context.Context {
	var values map[string]string
	if v := ctx.Value(refKeyPrefix{}); v != nil {
		values = v.(map[string]string)
		values = maps.Clone(values)
	} else {
		values = make(map[string]string)
	}

	values[mediaType] = prefix
	return context.WithValue(ctx, refKeyPrefix{}, values)
}

// MakeRefKey returns a stable ingest reference for desc.
//
// The returned key is used as a content-store reference to correlate ongoing
// fetch and push operations for the same descriptor. The key is derived from
// the descriptor digest and, when present, the
// [ocispec.AnnotationRefName] annotation.
//
// By default, the key is prefixed according to the descriptor media type:
//
//   - "manifest-" for manifest media types recognized by [images.IsManifestType]
//   - "index-" for index media types recognized by [images.IsIndexType]
//   - "layer-" for layer media types recognized by [images.IsLayerType]
//   - "config-" for config media types recognized by [images.IsKnownConfig]
//   - "attestation-" for attestation media types recognized by [images.IsAttestationType]
//
// Additional exact media type mappings may be provided through
// [WithMediaTypeKeyPrefix]. A context-provided mapping takes precedence over the
// built-in classification.
//
// If the media type is not recognized and no context override exists,
// MakeRefKey falls back to the "unknown-" prefix.
func MakeRefKey(ctx context.Context, desc ocispec.Descriptor) string {
	key := desc.Digest.String()
	if desc.Annotations != nil {
		if name, ok := desc.Annotations[ocispec.AnnotationRefName]; ok {
			key = fmt.Sprintf("%s@%s", name, desc.Digest.String())
		}
	}

	if v := ctx.Value(refKeyPrefix{}); v != nil {
		values := v.(map[string]string)
		if prefix := values[desc.MediaType]; prefix != "" {
			return prefix + "-" + key
		}
	}

	switch {
	case images.IsManifestType(desc.MediaType):
		return "manifest-" + key
	case images.IsIndexType(desc.MediaType):
		return "index-" + key
	case images.IsLayerType(desc.MediaType):
		return "layer-" + key
	case images.IsKnownConfig(desc.MediaType):
		return "config-" + key
	case images.IsAttestationType(desc.MediaType):
		return "attestation-" + key
	default:
		log.G(ctx).WithFields(log.Fields{
			"digest":       desc.Digest,
			"mediatype":    desc.MediaType,
			"artifactType": desc.ArtifactType,
		}).Debug("using generic reference key prefix for unclassified descriptor")
		return "unknown-" + key
	}
}

// FetchHandler returns a handler that will fetch all content into the ingester
// discovered in a call to Dispatch. Use with ChildrenHandler to do a full
// recursive fetch.
func FetchHandler(ingester content.Ingester, fetcher Fetcher) images.HandlerFunc {
	return func(ctx context.Context, desc ocispec.Descriptor) ([]ocispec.Descriptor, error) {
		ctx = log.WithLogger(ctx, log.G(ctx).WithFields(log.Fields{
			"digest":    desc.Digest,
			"mediatype": desc.MediaType,
			"size":      desc.Size,
		}))

		if desc.MediaType == images.MediaTypeDockerSchema1Manifest {
			return nil, fmt.Errorf("%v not supported", desc.MediaType)
		}
		err := Fetch(ctx, ingester, fetcher, desc)
		if errdefs.IsAlreadyExists(err) {
			return nil, nil
		}
		return nil, err
	}
}

// Fetch fetches the given digest into the provided ingester
func Fetch(ctx context.Context, ingester content.Ingester, fetcher Fetcher, desc ocispec.Descriptor) error {
	log.G(ctx).Debug("fetch")

	cw, err := content.OpenWriter(ctx, ingester, content.WithRef(MakeRefKey(ctx, desc)), content.WithDescriptor(desc))
	if err != nil {
		return err
	}
	defer cw.Close()

	ws, err := cw.Status()
	if err != nil {
		return err
	}

	if desc.Size == 0 {
		// most likely a poorly configured registry/web front end which responded with no
		// Content-Length header; unable (not to mention useless) to commit a 0-length entry
		// into the content store. Error out here otherwise the error sent back is confusing
		return fmt.Errorf("unable to fetch descriptor (%s) which reports content size of zero: %w", desc.Digest, errdefs.ErrInvalidArgument)
	}
	if desc.Size < 0 {
		return fmt.Errorf("unable to fetch descriptor (%s) which reports negative content size (%d): %w", desc.Digest, desc.Size, errdefs.ErrInvalidArgument)
	}
	if ws.Offset == desc.Size {
		// If writer is already complete, commit and return
		err := cw.Commit(ctx, desc.Size, desc.Digest)
		if err != nil && !errdefs.IsAlreadyExists(err) {
			return fmt.Errorf("failed commit on ref %q: %w", ws.Ref, err)
		}
		return err
	}

	if desc.Size == int64(len(desc.Data)) {
		return content.Copy(ctx, cw, bytes.NewReader(desc.Data), desc.Size, desc.Digest)
	}

	rc, err := fetcher.Fetch(ctx, desc)
	if err != nil {
		return err
	}

	// Keep the reader usable until Copy finishes: a writer may request a
	// reset after EOF, including while committing the content.
	defer rc.Close()

	return content.Copy(ctx, cw, rc, desc.Size, desc.Digest)
}

// PushHandler returns a handler that will push all content from the provider
// using a writer from the pusher.
func PushHandler(pusher Pusher, provider content.Provider) images.HandlerFunc {
	return func(ctx context.Context, desc ocispec.Descriptor) ([]ocispec.Descriptor, error) {
		ctx = log.WithLogger(ctx, log.G(ctx).WithFields(log.Fields{
			"digest":    desc.Digest,
			"mediatype": desc.MediaType,
			"size":      desc.Size,
		}))

		err := push(ctx, provider, pusher, desc)
		return nil, err
	}
}

func push(ctx context.Context, provider content.Provider, pusher Pusher, desc ocispec.Descriptor) error {
	if desc.Size < 0 {
		return fmt.Errorf("invalid descriptor size %d: %w", desc.Size, errdefs.ErrInvalidArgument)
	}
	log.G(ctx).Debug("push")

	var (
		cw  content.Writer
		err error
	)
	if cs, ok := pusher.(content.Ingester); ok {
		cw, err = content.OpenWriter(ctx, cs, content.WithRef(MakeRefKey(ctx, desc)), content.WithDescriptor(desc))
	} else {
		cw, err = pusher.Push(ctx, desc)
	}
	if err != nil {
		if !errdefs.IsAlreadyExists(err) {
			return err
		}

		return nil
	}
	defer cw.Close()

	ra, err := provider.ReaderAt(ctx, desc)
	if err != nil {
		return err
	}
	defer ra.Close()

	rd := io.NewSectionReader(ra, 0, desc.Size)
	return content.Copy(ctx, cw, rd, desc.Size, desc.Digest)
}

// PushContent pushes content specified by the descriptor from the provider.
//
// Base handlers can be provided which will be called before any push specific
// handlers.
//
// If the passed in content.Provider is also a content.InfoProvider (such as
// content.Manager) then this will also annotate the distribution sources using
// labels prefixed with "containerd.io/distribution.source".
func PushContent(ctx context.Context, pusher Pusher, desc ocispec.Descriptor, store content.Provider, limiter *semaphore.Weighted, platform platforms.MatchComparer, wrapper func(h images.Handler) images.Handler) error {

	var m sync.Mutex
	manifests := []ocispec.Descriptor{}
	indexStack := []ocispec.Descriptor{}

	filterHandler := images.HandlerFunc(func(ctx context.Context, desc ocispec.Descriptor) ([]ocispec.Descriptor, error) {
		if images.IsManifestType(desc.MediaType) {
			m.Lock()
			manifests = append(manifests, desc)
			m.Unlock()
			return nil, images.ErrStopHandler
		} else if images.IsIndexType(desc.MediaType) {
			m.Lock()
			indexStack = append(indexStack, desc)
			m.Unlock()
			return nil, images.ErrStopHandler
		}
		return nil, nil
	})

	pushHandler := PushHandler(pusher, store)

	platformFilterhandler := images.FilterPlatforms(images.ChildrenHandler(store), platform)

	var handler images.Handler
	if m, ok := store.(content.InfoProvider); ok {
		annotateHandler := annotateDistributionSourceHandler(platformFilterhandler, m)
		handler = images.Handlers(annotateHandler, filterHandler, pushHandler)
	} else {
		handler = images.Handlers(platformFilterhandler, filterHandler, pushHandler)
	}

	if wrapper != nil {
		handler = wrapper(handler)
	}

	if err := images.Dispatch(ctx, handler, limiter, desc); err != nil {
		return err
	}

	waves, err := orderPushDescriptors(ctx, store, manifests, indexStack)
	if err != nil {
		return err
	}

	wavePushHandler := images.HandlerFunc(func(ctx context.Context, desc ocispec.Descriptor) ([]ocispec.Descriptor, error) {
		descs, err := pushHandler(ctx, desc)
		if err != nil && images.IsIndexType(desc.MediaType) {
			// TODO(estesp): until we have a more complete method for index push, we need to report
			// missing dependencies in an index/manifest list by sensing the "400 Bad Request"
			// as a marker for this problem
			if errors.Unwrap(err) != nil && strings.Contains(errors.Unwrap(err).Error(), "400 Bad Request") {
				return nil, fmt.Errorf("manifest list/index references to blobs and/or manifests are missing in your target registry: %w", err)
			}
		}
		return descs, err
	})

	for _, wave := range waves {
		if err := images.Dispatch(ctx, wavePushHandler, limiter, wave...); err != nil {
			return err
		}
	}

	return nil
}

type descriptorDeps struct {
	subject  digest.Digest
	children []digest.Digest
	parsed   bool
}

// orderPushDescriptors partitions manifests and indexes into dependency-ordered
// push waves so descriptors within each wave can be pushed concurrently while
// ensuring:
//   - any in-batch OCI subject is pushed in an earlier wave than the manifest
//     or index that references it;
//   - any in-batch child manifest or index is pushed in an earlier wave than
//     the parent index referencing it.
//
// All input descriptors (including duplicates sharing a digest) are preserved
// 1:1. External subjects, self-references, cycles, and unreadable/unparseable
// blobs are handled without dropping descriptors or looping indefinitely.
func orderPushDescriptors(ctx context.Context, store content.Provider, manifests, indexStack []ocispec.Descriptor) ([][]ocispec.Descriptor, error) {
	total := len(manifests) + len(indexStack)
	if total == 0 {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if total == 1 {
		if len(manifests) == 1 {
			return [][]ocispec.Descriptor{{manifests[0]}}, nil
		}
		return [][]ocispec.Descriptor{{indexStack[0]}}, nil
	}

	// Base order: manifests first, followed by indexStack in reverse traversal
	// order (child indexes before parent indexes).
	nodes := make([]ocispec.Descriptor, 0, total)
	nodes = append(nodes, manifests...)
	for _, idx := range slices.Backward(indexStack) {
		nodes = append(nodes, idx)
	}

	indicesByDigest := make(map[digest.Digest][]int, total)
	for i, desc := range nodes {
		if desc.Digest != "" {
			indicesByDigest[desc.Digest] = append(indicesByDigest[desc.Digest], i)
		}
	}

	// Read each unique digest once to extract OCI subject and index children.
	depsByDigest := make(map[digest.Digest]descriptorDeps, len(indicesByDigest))
	for _, desc := range nodes {
		if desc.Digest == "" {
			continue
		}
		if _, seen := depsByDigest[desc.Digest]; seen {
			continue
		}
		p, err := content.ReadBlob(ctx, store, desc)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			depsByDigest[desc.Digest] = descriptorDeps{}
			continue
		}
		var doc struct {
			Subject   *ocispec.Descriptor  `json:"subject"`
			Manifests []ocispec.Descriptor `json:"manifests"`
		}
		if err := json.Unmarshal(p, &doc); err != nil {
			depsByDigest[desc.Digest] = descriptorDeps{}
			continue
		}
		deps := descriptorDeps{parsed: true}
		if doc.Subject != nil {
			deps.subject = doc.Subject.Digest
		}
		if len(doc.Manifests) > 0 {
			deps.children = make([]digest.Digest, 0, len(doc.Manifests))
			for _, child := range doc.Manifests {
				if child.Digest != "" {
					deps.children = append(deps.children, child.Digest)
				}
			}
		}
		depsByDigest[desc.Digest] = deps
	}

	dependents := make([][]int, total)
	inDegree := make([]int, total)
	seenMark := make([]int, total)

	addEdge := func(from, to int) {
		if from == to || (nodes[from].Digest != "" && nodes[from].Digest == nodes[to].Digest) {
			return
		}
		if seenMark[from] == to+1 {
			return
		}
		seenMark[from] = to + 1
		dependents[from] = append(dependents[from], to)
		inDegree[to]++
	}

	for to, desc := range nodes {
		deps := depsByDigest[desc.Digest]
		if !deps.parsed {
			// If an index blob could not be read or parsed, preserve the base
			// order (manifests and earlier child indexes before this index)
			// without blocking descriptors whose subject is this index.
			if images.IsIndexType(desc.MediaType) {
				for from := range to {
					if desc.Digest != "" && depsByDigest[nodes[from].Digest].subject == desc.Digest {
						continue
					}
					addEdge(from, to)
				}
			}
			continue
		}

		if deps.subject != "" {
			for _, from := range indicesByDigest[deps.subject] {
				addEdge(from, to)
			}
		}

		if images.IsIndexType(desc.MediaType) {
			for _, childDigest := range deps.children {
				for _, from := range indicesByDigest[childDigest] {
					addEdge(from, to)
				}
			}
		}
	}

	var wave []int
	for i := range nodes {
		if inDegree[i] == 0 {
			wave = append(wave, i)
		}
	}

	var waves [][]ocispec.Descriptor
	pushed := make([]bool, total)
	remaining := total

	for remaining > 0 {
		if len(wave) == 0 {
			// Break cycles deterministically by selecting the earliest unpushed
			// node with the smallest remaining in-degree.
			pick := -1
			for i := range nodes {
				if pushed[i] {
					continue
				}
				if pick == -1 || inDegree[i] < inDegree[pick] {
					pick = i
				}
			}
			wave = []int{pick}
		}

		descs := make([]ocispec.Descriptor, 0, len(wave))
		var nextWave []int
		for _, idx := range wave {
			pushed[idx] = true
			remaining--
			descs = append(descs, nodes[idx])
			for _, depOf := range dependents[idx] {
				inDegree[depOf]--
				if !pushed[depOf] && inDegree[depOf] == 0 {
					nextWave = append(nextWave, depOf)
				}
			}
		}
		waves = append(waves, descs)
		slices.Sort(nextWave)
		wave = nextWave
	}

	return waves, nil
}

// SkipNonDistributableBlobs returns a handler that skips blobs that have a media type that is "non-distributeable".
// An example of this kind of content would be a Windows base layer, which is not supposed to be redistributed.
//
// This is based on the media type of the content:
//   - application/vnd.oci.image.layer.nondistributable
//   - application/vnd.docker.image.rootfs.foreign
func SkipNonDistributableBlobs(f images.HandlerFunc) images.HandlerFunc {
	return func(ctx context.Context, desc ocispec.Descriptor) ([]ocispec.Descriptor, error) {
		if images.IsNonDistributable(desc.MediaType) {
			log.G(ctx).WithField("digest", desc.Digest).WithField("mediatype", desc.MediaType).Debug("Skipping non-distributable blob")
			return nil, images.ErrSkipDesc
		}

		children, err := f(ctx, desc)
		if err != nil {
			return nil, err
		}
		if len(children) == 0 {
			return nil, nil
		}

		out := make([]ocispec.Descriptor, 0, len(children))
		for _, child := range children {
			if !images.IsNonDistributable(child.MediaType) {
				out = append(out, child)
			} else {
				log.G(ctx).WithField("digest", child.Digest).WithField("mediatype", child.MediaType).Debug("Skipping non-distributable blob")
			}
		}
		return out, nil
	}
}

// FilterManifestByPlatformHandler allows Handler to handle non-target
// platform's manifest and configuration data.
func FilterManifestByPlatformHandler(f images.HandlerFunc, m platforms.Matcher) images.HandlerFunc {
	return func(ctx context.Context, desc ocispec.Descriptor) ([]ocispec.Descriptor, error) {
		children, err := f(ctx, desc)
		if err != nil {
			return nil, err
		}

		// no platform information
		if desc.Platform == nil || m == nil {
			return children, nil
		}

		if images.IsManifestType(desc.MediaType) && !m.Match(*desc.Platform) {
			var descs []ocispec.Descriptor
			for _, child := range children {
				if images.IsConfigType(child.MediaType) {
					descs = append(descs, child)
				}
			}
			return descs, nil
		}
		return children, nil
	}
}

// annotateDistributionSourceHandler add distribution source label into
// annotation of config or blob descriptor.
func annotateDistributionSourceHandler(f images.HandlerFunc, provider content.InfoProvider) images.HandlerFunc {
	return func(ctx context.Context, desc ocispec.Descriptor) ([]ocispec.Descriptor, error) {
		children, err := f(ctx, desc)
		if err != nil {
			return nil, err
		}

		// Distribution source is only used for config or blob but may be inherited from
		// a manifest or manifest list
		if !images.IsManifestType(desc.MediaType) && !images.IsIndexType(desc.MediaType) {
			return children, nil
		}

		parentSourceAnnotations := desc.Annotations
		var parentLabels map[string]string
		if pi, err := provider.Info(ctx, desc.Digest); err != nil {
			if !errdefs.IsNotFound(err) {
				return nil, err
			}
		} else {
			parentLabels = pi.Labels
		}

		for i := range children {
			child := children[i]

			info, err := provider.Info(ctx, child.Digest)
			if err != nil {
				if !errdefs.IsNotFound(err) {
					return nil, err
				}
			}
			copyDistributionSourceLabels(info.Labels, &child)

			// Annotate with parent labels for cross repo mount or fetch.
			// Parent sources may apply to all children since most registries
			// enforce that children exist before the manifests.
			copyDistributionSourceLabels(parentSourceAnnotations, &child)
			copyDistributionSourceLabels(parentLabels, &child)

			children[i] = child
		}
		return children, nil
	}
}

func copyDistributionSourceLabels(from map[string]string, to *ocispec.Descriptor) {
	for k, v := range from {
		if !strings.HasPrefix(k, labels.LabelDistributionSource+".") {
			continue
		}

		if to.Annotations == nil {
			to.Annotations = make(map[string]string)
		} else {
			// Only propagate the parent label if the child doesn't already have it.
			if _, has := to.Annotations[k]; has {
				continue
			}
		}
		to.Annotations[k] = v
	}
}
