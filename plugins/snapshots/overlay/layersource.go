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

// The prefix is separate from containerd.io/snapshot to avoid the label being
// inherited from an image annotation.
const labelPrefix = "io.containerd.overlayfs.v1/"

const (
	layerSourceKindLabel        = labelPrefix + "layer.source"
	layerSourceRefLabel         = labelPrefix + "layer.ref"
	layerSourceCacheDigestLabel = labelPrefix + "layer.cache.digest"
)

type layerSourceKind string

const (
	layerSourceLocal layerSourceKind = ""

	layerSourceCache layerSourceKind = "cache"
)

type layerSource struct {
	Kind        layerSourceKind
	Ref         string
	CacheDigest digest.Digest
}

func (l layerSource) populated() bool {
	return l.Kind != layerSourceLocal
}

func (l layerSource) owned() bool {
	return l.Kind == layerSourceLocal
}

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
		return layerSource{}, fmt.Errorf("snapshot %q records an unknown layer source %q", info.Name, src.Kind)
	}
}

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

func stripPrivateLabelsOpt(info *snapshots.Info) error {
	info.Labels = stripPrivateLabels(info.Labels)
	return nil
}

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
