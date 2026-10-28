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

import "github.com/docker/go-metrics"

var (
	cacheLookups metrics.LabeledCounter

	cacheHits metrics.LabeledCounter

	cacheHitBytes metrics.Counter

	cacheErrors metrics.LabeledCounter
)

func init() {
	ns := metrics.NewNamespace("containerd", "overlayfs", nil)

	cacheLookups = ns.NewLabeledCounter("layer_cache_lookups", "layer content cache lookups by result", "result")
	cacheHits = ns.NewLabeledCounter("layer_cache_hits", "layer content cache hits by serving cache", "cache")
	cacheHitBytes = ns.NewCounter("layer_cache_hit_bytes", "bytes of layer content served from a layer content cache")
	cacheErrors = ns.NewLabeledCounter("layer_cache_errors", "layer content cache lookup errors", "reason", "cache")

	metrics.Register(ns)
}
