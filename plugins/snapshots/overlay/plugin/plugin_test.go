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
	"testing"

	"github.com/containerd/platforms"
)

// The client checks the platforms the snapshotter plugin advertises before
// unpacking an image with OS features (see Client.GetSnapshotterSupportedPlatforms).
// The walking differ extracts native EROFS layers, so the advertised platforms
// must match images with the "erofs" OS feature too.
func TestSnapshotterPlatforms(t *testing.T) {
	matcher := platforms.Any(snapshotterPlatforms()...)

	if p := platforms.DefaultSpec(); !matcher.Match(p) {
		t.Errorf("advertised platforms do not match the default platform %s", platforms.FormatAll(p))
	}

	erofs := platforms.DefaultSpec()
	erofs.OSFeatures = []string{"erofs"}
	if !matcher.Match(erofs) {
		t.Errorf("advertised platforms do not match the erofs platform %s", platforms.FormatAll(erofs))
	}
}
