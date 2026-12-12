//go:build linux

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

package overlay

import (
	"crypto/sha256"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/containerd/errdefs"
	"github.com/opencontainers/go-digest"

	"github.com/containerd/containerd/v2/core/snapshots"
)

type fileStamp struct {
	stat syscall.Stat_t
}

func stampFromFileInfo(fi os.FileInfo) (fileStamp, error) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fileStamp{}, fmt.Errorf("unexpected FileInfo sys type %T", fi.Sys())
	}
	// Populate only identity and modification fields in a zeroed Stat_t so
	// value equality ignores unrelated fields (such as Atim) while keeping
	// native field types portable across Linux architectures (e.g., uint32 Dev
	// on MIPS).
	return fileStamp{
		stat: syscall.Stat_t{
			Dev:  st.Dev,
			Ino:  st.Ino,
			Size: st.Size,
			Mtim: st.Mtim,
			Ctim: st.Ctim,
		},
	}, nil
}

func statFileStamp(path string) (fileStamp, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return fileStamp{}, err
	}
	return stampFromFileInfo(fi)
}

func hashFileWithStamp(path string) (digest.Digest, fileStamp, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fileStamp{}, err
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return "", fileStamp{}, err
	}
	if !fi.Mode().IsRegular() {
		return "", fileStamp{}, fmt.Errorf("%q is not a regular file", path)
	}
	stamp, err := stampFromFileInfo(fi)
	if err != nil {
		return "", fileStamp{}, err
	}

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", fileStamp{}, err
	}
	return digest.NewDigest(digest.SHA256, h), stamp, nil
}

func hashFile(path string) (digest.Digest, error) {
	d, _, err := hashFileWithStamp(path)
	return d, err
}

// labelPrefix namespaces the labels the snapshotter records about a snapshot
// for its own use.
//
// The prefix sits outside "containerd.io/snapshot/", whose labels are inherited
// from image annotations (see snapshots.FilterInheritedLabels): a manifest could
// otherwise claim its layer lives at any path on the host. The same filter runs
// on everything the metadata snapshotter passes down, and this snapshotter also
// drops caller-supplied labels under labelPrefix in Prepare, View, Commit, and
// Update as defense-in-depth for direct callers. They stay readable: Stat and
// Walk report the backend's labels alongside the metadata store's.
const labelPrefix = "io.containerd.overlayfs.v1/"

const (
	// layerSourceKindLabel records where a snapshot's layer directory comes from.
	layerSourceKindLabel = labelPrefix + "layer.source"
	// layerSourceRefLabel records which layer directory, in the form the kind
	// defines. A cache ref is an absolute path.
	layerSourceRefLabel = labelPrefix + "layer.ref"
	// layerSourceCacheDigestLabel records the SHA-256 digest of the cache's
	// metadata.db when the layer was staged, so a cache rebuilt at the same path
	// (reusing numeric snapshot IDs for different layers) is rejected instead of
	// silently mounting the wrong layer's files.
	layerSourceCacheDigestLabel = labelPrefix + "layer.cache.digest"
)

// layerSourceKind identifies where a snapshot's layer directory comes from,
// which determines what may be done with it. How a layer is composed into a
// mount does not depend on its kind.
type layerSourceKind string

const (
	// layerSourceLocal is a directory stored in the snapshot directory itself,
	// populated there by a differ. A snapshot that records no source has one.
	layerSourceLocal layerSourceKind = ""

	// layerSourceCache is a directory in an operator-owned layer content cache,
	// shared with every other snapshot of that layer. It is pre-populated, so
	// it is complete before anything is applied. It must never be written to.
	layerSourceCache layerSourceKind = "cache"
)

// layerSource records where a snapshot's layer directory comes from. Ref is
// kind-specific and empty for a local directory; for a cached one it is the
// absolute path of the cached snapshot's fs directory, which is mounted
// directly, and CacheDigest is the SHA-256 digest of the cache's metadata.db at
// the time the snapshot was staged.
type layerSource struct {
	Kind        layerSourceKind
	Ref         string
	CacheDigest digest.Digest
}

// populated reports whether the layer directory is already complete when the
// snapshot is prepared. Nothing is fetched or applied into such a snapshot.
func (l layerSource) populated() bool {
	return l.Kind != layerSourceLocal
}

// owned reports whether the layer directory belongs to this snapshot alone.
// Such a directory may be written, have its attributes changed, and be removed
// with the snapshot. A directory from any other source is shared and must be
// left untouched.
func (l layerSource) owned() bool {
	return l.Kind == layerSourceLocal
}

// labels returns the labels recording this source. A local directory does not
// record one. It returns nil for such a directory.
func (l layerSource) labels() map[string]string {
	if !l.populated() {
		return nil
	}
	labels := map[string]string{
		layerSourceKindLabel: string(l.Kind),
		layerSourceRefLabel:  l.Ref,
	}
	if l.CacheDigest != "" {
		labels[layerSourceCacheDigestLabel] = l.CacheDigest.String()
	}
	return labels
}

// layerSourceFromInfo returns the layer source recorded on a snapshot, or a
// local one if the snapshot does not record a source.
func layerSourceFromInfo(info snapshots.Info) (layerSource, error) {
	src := layerSource{
		Kind: layerSourceKind(info.Labels[layerSourceKindLabel]),
		Ref:  info.Labels[layerSourceRefLabel],
	}
	cacheDigestStr := info.Labels[layerSourceCacheDigestLabel]
	switch src.Kind {
	case layerSourceLocal:
		if src.Ref != "" || cacheDigestStr != "" {
			return layerSource{}, fmt.Errorf("snapshot %q records a %q layer source with ref %q / cache digest %q", info.Name, src.Kind, src.Ref, cacheDigestStr)
		}
		return layerSource{}, nil
	case layerSourceCache:
		if src.Ref == "" || !filepath.IsAbs(src.Ref) {
			return layerSource{}, fmt.Errorf("snapshot %q records a %q layer source with invalid ref %q", info.Name, src.Kind, src.Ref)
		}
		if cacheDigestStr == "" {
			return layerSource{}, fmt.Errorf("snapshot %q records a %q layer source without cache digest", info.Name, src.Kind)
		}
		d, err := digest.Parse(cacheDigestStr)
		if err != nil {
			return layerSource{}, fmt.Errorf("snapshot %q records a %q layer source with invalid cache digest %q: %w", info.Name, src.Kind, cacheDigestStr, err)
		}
		src.CacheDigest = d
		return src, nil
	default:
		// A newer version of the snapshotter recorded a source this one does
		// not implement. Mounting the directory would apply rules this version
		// does not have.
		return layerSource{}, fmt.Errorf("snapshot %q records an unknown layer source %q", info.Name, src.Kind)
	}
}

// privateLabels returns the subset of labels the snapshotter records for
// itself.
func privateLabels(labels map[string]string) map[string]string {
	var private map[string]string
	for k, v := range labels {
		if strings.HasPrefix(k, labelPrefix) {
			if private == nil {
				private = make(map[string]string, 3)
			}
			private[k] = v
		}
	}
	return private
}

// stripPrivateLabels returns labels with any keys under labelPrefix removed.
// When no private keys are present it returns labels unchanged without
// allocating; otherwise it returns a new map so the caller's map is not mutated.
func stripPrivateLabels(labels map[string]string) map[string]string {
	for k := range labels {
		if strings.HasPrefix(k, labelPrefix) {
			clean := make(map[string]string, len(labels))
			for k2, v2 := range labels {
				if !strings.HasPrefix(k2, labelPrefix) {
					clean[k2] = v2
				}
			}
			return clean
		}
	}
	return labels
}

// stripPrivateLabelsOpt removes any caller-supplied keys under labelPrefix
// from snapshot options before the snapshotter applies its own private labels.
func stripPrivateLabelsOpt(info *snapshots.Info) error {
	info.Labels = stripPrivateLabels(info.Labels)
	return nil
}

// mergePrivateLabels strips caller-supplied keys under labelPrefix from caller
// and merges back the snapshotter's own private labels from current without
// mutating caller.
func mergePrivateLabels(caller, current map[string]string) map[string]string {
	clean := stripPrivateLabels(caller)
	private := privateLabels(current)
	if len(private) == 0 {
		return clean
	}
	merged := make(map[string]string, len(clean)+len(private))
	maps.Copy(merged, clean)
	maps.Copy(merged, private)
	return merged
}

// cacheRootFromLayerDir derives the cache snapshotter root from a recorded
// cached layer path ("<cacheRoot>/snapshots/<id>/fs").
func cacheRootFromLayerDir(ref string) (string, bool) {
	cleaned := filepath.Clean(ref)
	if !filepath.IsAbs(cleaned) || filepath.Base(cleaned) != "fs" {
		return "", false
	}
	snapDir := filepath.Dir(cleaned)
	snapID := filepath.Base(snapDir)
	if snapID == "" || snapID == "." || snapID == "/" {
		return "", false
	}
	snapsDir := filepath.Dir(snapDir)
	if filepath.Base(snapsDir) != "snapshots" {
		return "", false
	}
	cacheRoot := filepath.Dir(snapsDir)
	if cacheRoot == "" || cacheRoot == "." {
		return "", false
	}
	return cacheRoot, true
}

func (o *snapshotter) verifyCacheDigest(src layerSource, snapName string, verifiedCaches map[string]digest.Digest) error {
	cacheRoot, ok := cacheRootFromLayerDir(src.Ref)
	if !ok {
		return fmt.Errorf("cached layer directory %q for snapshot %q has unexpected path layout: %w", src.Ref, snapName, errdefs.ErrFailedPrecondition)
	}
	actual, ok := verifiedCaches[cacheRoot]
	if !ok {
		var err error
		actual, err = o.currentCacheDigest(cacheRoot)
		if err != nil {
			dbPath := filepath.Join(cacheRoot, "metadata.db")
			return fmt.Errorf("cached layer directory %q for snapshot %q could not verify cache metadata.db %q (layer_content_caches unmounted or modified after pull): %w", src.Ref, snapName, dbPath, err)
		}
		if verifiedCaches != nil {
			verifiedCaches[cacheRoot] = actual
		}
	}
	if actual != src.CacheDigest {
		return fmt.Errorf("cached layer directory %q for snapshot %q belongs to a different cache build (expected %s, got %s; layer_content_caches rebuilt or modified after pull): %w", src.Ref, snapName, src.CacheDigest, actual, errdefs.ErrFailedPrecondition)
	}
	return nil
}

// resolveLayerDir returns the path of a snapshot's layer directory together
// with where it came from. A local directory lives in the snapshot directory.
// Any other is mounted from its source. Nothing in the snapshot aliases content
// it does not own.
//
// A recorded source that does not resolve is an error, not a miss. Reporting it
// as absent would let the caller treat the layer as unapplied or mount an empty
// local snapshot directory in its place.
func (o *snapshotter) resolveLayerDir(id string, info snapshots.Info) (string, layerSource, error) {
	return o.resolveLayerDirWithCacheCheck(id, info, nil)
}

func (o *snapshotter) resolveLayerDirWithCacheCheck(id string, info snapshots.Info, verifiedCaches map[string]digest.Digest) (string, layerSource, error) {
	src, err := layerSourceFromInfo(info)
	if err != nil {
		return "", layerSource{}, err
	}
	if src.populated() {
		fi, err := os.Lstat(src.Ref)
		if err != nil {
			return "", src, fmt.Errorf("cached layer directory %q for snapshot %q is unusable (layer_content_caches unmounted or modified after pull): %w", src.Ref, info.Name, err)
		}
		if !fi.IsDir() {
			return "", src, fmt.Errorf("cached layer directory %q for snapshot %q is not a directory (layer_content_caches modified after pull): %w", src.Ref, info.Name, errdefs.ErrFailedPrecondition)
		}
		if err := o.verifyCacheDigest(src, info.Name, verifiedCaches); err != nil {
			return "", src, err
		}
		return src.Ref, src, nil
	}

	// A local layer directory is a directory this snapshotter created inside the
	// snapshot directory. Lstat answers without following a link. A link would
	// hand back a path outside the directory as though the snapshot owned it.
	layerDir := filepath.Join(o.root, "snapshots", id, "fs")
	fi, err := os.Lstat(layerDir)
	if err != nil {
		return "", src, fmt.Errorf("failed to stat layer directory %q: %w", layerDir, err)
	}
	if !fi.IsDir() {
		return "", src, fmt.Errorf("layer directory %q is not a directory: %w", layerDir, errdefs.ErrFailedPrecondition)
	}
	return layerDir, src, nil
}
