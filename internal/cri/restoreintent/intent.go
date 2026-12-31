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

// Package restoreintent guards the reserved CRI VM restore protocol. It does not
// resolve artifacts, acquire claims, or enable a restore consumer.
package restoreintent

import (
	"fmt"
	"regexp"

	"github.com/containerd/errdefs"
)

const ManifestAnnotation = "io.katacontainers.experimental.restore.manifest"

// RuntimeAnnotation marks an internally validated live checkpoint import. It is
// added by CRI after checkpoint metadata has been read, never trusted directly
// from a workload CreateContainer request.
const RuntimeAnnotation = "io.containerd.checkpoint.restore"

// PhaseAnnotation carries the trusted two-phase restore phase on a workload
// spec (mirrors client.RestorePhaseAnnotation). CRI sets it only after the
// sandbox admitted the manifest digest; it steers the shim's StartShim routing
// so a phase-two workload joins the restored sandbox's shim instead of being
// dispatched standalone like the legacy direct-CRI restore. Reserved like
// RuntimeAnnotation: never trusted from a request or a checkpoint image.
const PhaseAnnotation = "io.containerd.restore.phase"

// Handler is reserved for a future canary. No runtime is configured by this code.
const Handler = "kata-fc-restore-canary"

var digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// Validate must run before logging request payloads or acquiring any resource.
// Presence, not a nonempty value, selects restore; malformed requests must never
// fall back to cold creation. Missing annotation leaves the ordinary path alone.
func Validate(annotations map[string]string, handler string) error {
	digest, present := annotations[ManifestAnnotation]
	if !present {
		return nil
	}
	if handler != Handler {
		return fmt.Errorf("VM restore requires the dedicated handler: %w", errdefs.ErrInvalidArgument)
	}
	if !digestPattern.MatchString(digest) {
		return fmt.Errorf("invalid VM restore digest reference: %w", errdefs.ErrInvalidArgument)
	}
	return nil
}

// Gate keeps callers without a connected resolver/session fail-closed.
func Gate(annotations map[string]string, handler string) error {
	if err := Validate(annotations, handler); err != nil {
		return err
	}
	if _, present := annotations[ManifestAnnotation]; !present {
		return nil
	}
	return fmt.Errorf("VM restore resolver and session are not connected: %w", errdefs.ErrFailedPrecondition)
}
