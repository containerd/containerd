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

package images

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/containerd/platforms"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/core/images/imagetest"
)

// TestBuildCacheSkipsNonFilesystemLayers verifies that a standalone
// chunk-index layer and a device layer (see the EROFS image layer format
// specification, https://github.com/erofs/erofs-image-spec, §2.2 and §2.4) get
// no cache entry, since neither is a filesystem image.
func TestBuildCacheSkipsNonFilesystemLayers(t *testing.T) {
	for _, tc := range []struct {
		name      string
		mediaType string
		role      string
	}{
		{name: "chunk-index", mediaType: images.MediaTypeErofsChunkIndex},
		{name: "device", mediaType: ocispec.MediaTypeImageLayer, role: images.ErofsRoleDevice},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			cs := imagetest.NewContentStore(ctx, t)

			layer := cs.Blob(tc.mediaType, []byte("not-a-tar-stream")).Descriptor
			if tc.role != "" {
				layer.Annotations = map[string]string{images.AnnotationErofsRole: tc.role}
			}
			config := cs.JSONObject(ocispec.MediaTypeImageConfig, ocispec.Image{
				Platform: platforms.DefaultSpec(),
				RootFS:   ocispec.RootFS{Type: "layers"},
			}).Descriptor
			manifest := cs.Manifest(imagetest.Content{Descriptor: config}, imagetest.Content{Descriptor: layer}).Descriptor

			cacheDir := filepath.Join(t.TempDir(), "cache")
			if err := buildCache(ctx, cs.Store, manifest, platforms.All, cacheDir, false); err != nil {
				t.Fatalf("buildCache: %v", err)
			}
			if _, err := os.Stat(cacheDir); !os.IsNotExist(err) {
				t.Errorf("buildCache created %s for a %s layer, want no cache entries (stat error: %v)", cacheDir, tc.name, err)
			}
		})
	}
}
