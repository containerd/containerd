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
	"errors"
	"fmt"
	"io"

	"github.com/containerd/callscreen"
	"github.com/containerd/containerd/v2/core/remotes"
	"github.com/containerd/errdefs"
	imagespec "github.com/opencontainers/image-spec/specs-go/v1"
	crierrors "k8s.io/cri-api/pkg/errors"
)

func invalidProfile(err error) error {
	return fmt.Errorf("%w: %w", crierrors.ErrSecurityProfileInvalid, err)
}

func profileRegistryError(err error) error {
	if errdefs.IsNotFound(err) || (errdefs.IsFailedPrecondition(err) && !errors.Is(err, callscreen.ErrDenied)) {
		return invalidProfile(err)
	}
	return fmt.Errorf("%w: %w", crierrors.ErrRegistryUnavailable, err)
}

// fetchProfileBlob bounds both advertised and actual size, and checks the digest
// even when a custom resolver or mirror supplies the bytes.
func fetchProfileBlob(ctx context.Context, fetcher remotes.Fetcher, desc imagespec.Descriptor, limit int64) ([]byte, error) {
	// Security profile artifacts are fetched from the registry that resolved the
	// reference. Do not follow manifest-provided URLs to unrelated endpoints.
	desc.URLs = nil
	if desc.Size < 0 || desc.Size > limit {
		return nil, invalidProfile(errors.New("artifact blob exceeds size limit"))
	}
	if err := desc.Digest.Validate(); err != nil {
		return nil, invalidProfile(err)
	}
	data := desc.Data
	if data == nil {
		r, err := fetcher.Fetch(ctx, desc)
		if err != nil {
			return nil, profileRegistryError(err)
		}
		defer r.Close()
		data, err = io.ReadAll(io.LimitReader(r, limit+1))
		if err != nil {
			return nil, profileRegistryError(err)
		}
	}
	if int64(len(data)) != desc.Size || int64(len(data)) > limit {
		return nil, invalidProfile(errors.New("artifact blob size mismatch or limit exceeded"))
	}
	verifier := desc.Digest.Verifier()
	if _, err := verifier.Write(data); err != nil {
		return nil, invalidProfile(err)
	}
	if !verifier.Verified() {
		return nil, invalidProfile(errors.New("artifact blob digest mismatch"))
	}
	return data, nil
}
