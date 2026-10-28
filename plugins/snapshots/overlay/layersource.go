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
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/containerd/errdefs"

	"github.com/containerd/containerd/v2/core/snapshots"
)

// The prefix is separate from containerd.io/snapshot to avoid the label being
// inherited from an image annotation.
const labelPrefix = "io.containerd.overlayfs.v1/"

const (
	layerSourceKindLabel = labelPrefix + "layer.source"
	layerSourceRefLabel  = labelPrefix + "layer.ref"
)

type layerSourceKind string

const (
	layerSourceLocal layerSourceKind = ""

	layerSourceCache layerSourceKind = "cache"
)

type layerSource struct {
	Kind layerSourceKind
	Ref  string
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
	return map[string]string{
		layerSourceKindLabel: string(l.Kind),
		layerSourceRefLabel:  l.Ref,
	}
}

func layerSourceFromInfo(info snapshots.Info) (layerSource, error) {
	src := layerSource{
		Kind: layerSourceKind(info.Labels[layerSourceKindLabel]),
		Ref:  info.Labels[layerSourceRefLabel],
	}
	switch src.Kind {
	case layerSourceLocal:
		if src.Ref != "" {
			return layerSource{}, fmt.Errorf("snapshot %q records a %q layer source with ref %q", info.Name, src.Kind, src.Ref)
		}
		return layerSource{}, nil
	case layerSourceCache:
		if src.Ref == "" || !filepath.IsAbs(src.Ref) {
			return layerSource{}, fmt.Errorf("snapshot %q records a %q layer source with invalid ref %q", info.Name, src.Kind, src.Ref)
		}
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
				private = make(map[string]string, 2)
			}
			private[k] = v
		}
	}
	return private
}

func (o *snapshotter) resolveLayerDir(id string, info snapshots.Info) (string, layerSource, error) {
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
