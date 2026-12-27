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

package unpack

import (
	"context"
	"fmt"

	"github.com/containerd/log"
	"github.com/opencontainers/go-digest"

	"github.com/containerd/containerd/v2/internal/unpackerr"
)

// layerError logs the original failure on the node. Build the client message
// from a fixed operation and a validated digest, never from plugin text.
func layerError(ctx context.Context, operation string, layer digest.Digest, err error) error {
	log.G(ctx).WithError(err).WithField("layer", layer).Warn(operation)
	if layer.Validate() == nil {
		operation += " " + layer.String()
	}
	return fmt.Errorf("%s: %w", operation, unpackerr.New(err))
}
