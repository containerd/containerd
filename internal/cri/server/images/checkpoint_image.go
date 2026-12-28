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
	"encoding/json"

	"github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/images"
)

// checkpointRuntimeLabel is the annotation client.Checkpoint stamps on the
// checkpoint image index.
const checkpointRuntimeLabel = "io.containerd.checkpoint.runtime"

// isCheckpointImage reports whether the image is a checkpoint index produced
// by the checkpoint flow (client.Checkpoint / CheckpointContainer): the target
// is an OCI index carrying the checkpoint runtime annotation or containing a
// containerd checkpoint payload manifest. Such images have no OCI config;
// resolving one through the ordinary config path fails and would keep the
// checkpoint image out of the CRI cache (kubelet then sees ErrImageNeverPull).
func isCheckpointImage(ctx context.Context, img client.Image) bool {
	target := img.Target()
	if target.MediaType != "application/vnd.oci.image.index.v1+json" {
		return false
	}
	if target.Annotations[checkpointRuntimeLabel] != "" {
		return true
	}
	// The content store behind the in-process client requires a namespace in
	// ctx (metadata contentStore.NamespaceRequired); use the caller's context.
	raw, err := content.ReadBlob(ctx, img.ContentStore(), target)
	if err != nil {
		return false
	}
	var index struct {
		Manifests []struct {
			MediaType string `json:"mediaType"`
		} `json:"manifests"`
	}
	if json.Unmarshal(raw, &index) != nil {
		return false
	}
	for _, m := range index.Manifests {
		if m.MediaType == images.MediaTypeContainerd1Checkpoint {
			return true
		}
	}
	return false
}
