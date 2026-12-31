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

package imageverifier

import (
	"context"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

type ImageVerifier interface {
	VerifyImage(ctx context.Context, name string, desc ocispec.Descriptor) (*Judgement, error)
}

// SecurityProfilePolicy is optional. A non-empty revision permits reuse of
// successful verification for the same digest-pinned security profile reference.
// It must change whenever the verifier's effective policy changes.
type SecurityProfilePolicy interface {
	SecurityProfilePolicyRevision() string
}

type Judgement struct {
	OK     bool
	Reason string
	// Offline confirms that verification made no registry requests.
	// Leave false when registry access is unknown.
	Offline bool
	// NoPolicy indicates that no verifier ran. Do not persist this as an approval.
	NoPolicy bool
}
