//go:build !linux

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

package server

import (
	"context"
	"fmt"

	"github.com/containerd/errdefs"
)

// SetCriuState persists the CRIU state annotation into the container OCI spec.
// The OCI spec helpers it relies on are linux-only, so other platforms report
// the operation as unsupported instead of failing to build.
func SetCriuState(ctx context.Context, configPath, criuState string) error {
	return fmt.Errorf("SetCriuState is not supported on this platform: %w", errdefs.ErrNotImplemented)
}
