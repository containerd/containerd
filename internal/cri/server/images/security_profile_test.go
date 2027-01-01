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
	"bytes"
	"context"
	"fmt"
	"io"
	"testing"
	"testing/iotest"

	"github.com/containerd/callscreen"
	"github.com/containerd/containerd/v2/core/remotes"
	profilestore "github.com/containerd/containerd/v2/internal/cri/store/securityprofile"
	"github.com/containerd/errdefs"
	digest "github.com/opencontainers/go-digest"
	imagespec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
	crierrors "k8s.io/cri-api/pkg/errors"
)

func TestSecurityProfileBlobIntegrity(t *testing.T) {
	data := []byte("{}")
	fetcher := remotes.FetcherFunc(func(context.Context, imagespec.Descriptor) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(data)), nil
	})
	for _, desc := range []imagespec.Descriptor{
		{Digest: digest.FromString("different"), Size: int64(len(data))},
		{Digest: digest.FromBytes(data), Size: 1},
		{Digest: digest.FromBytes(data), Size: profilestore.MaxSize + 1},
	} {
		_, err := fetchProfileBlob(context.Background(), fetcher, desc, profilestore.MaxSize)
		require.ErrorContains(t, err, crierrors.ErrSecurityProfileInvalid.Error())
	}
}

func TestSecurityProfileBlobErrors(t *testing.T) {
	desc := imagespec.Descriptor{Digest: digest.FromString("{}"), Size: 2}
	for _, tc := range []struct {
		name string
		err  error
		want error
	}{
		{"missing", errdefs.ErrNotFound, crierrors.ErrSecurityProfileInvalid},
		{"precondition", errdefs.ErrFailedPrecondition, crierrors.ErrSecurityProfileInvalid},
		{"policy", fmt.Errorf("%w: %w", errdefs.ErrFailedPrecondition, callscreen.ErrDenied), crierrors.ErrRegistryUnavailable},
		{"transient", io.ErrUnexpectedEOF, crierrors.ErrRegistryUnavailable},
	} {
		for _, stage := range []string{"fetch", "read"} {
			t.Run(tc.name+"/"+stage, func(t *testing.T) {
				fetcher := remotes.FetcherFunc(func(context.Context, imagespec.Descriptor) (io.ReadCloser, error) {
					if stage == "fetch" {
						return nil, tc.err
					}
					return io.NopCloser(iotest.ErrReader(tc.err)), nil
				})
				_, err := fetchProfileBlob(t.Context(), fetcher, desc, profilestore.MaxSize)
				require.ErrorIs(t, err, tc.want)
				if tc.want == crierrors.ErrRegistryUnavailable {
					require.NotErrorIs(t, err, crierrors.ErrSecurityProfileInvalid)
				}
			})
		}
	}
}

type profileBlobReader struct {
	*bytes.Reader
	closed bool
}

func (r *profileBlobReader) Close() error {
	r.closed = true
	return nil
}

func TestSecurityProfileBlobReadLimit(t *testing.T) {
	const limit = 16
	data := make([]byte, 2*limit)
	r := &profileBlobReader{Reader: bytes.NewReader(data)}
	fetcher := remotes.FetcherFunc(func(context.Context, imagespec.Descriptor) (io.ReadCloser, error) {
		return r, nil
	})
	desc := imagespec.Descriptor{Digest: digest.FromBytes(data[:limit]), Size: limit}
	_, err := fetchProfileBlob(t.Context(), fetcher, desc, limit)
	require.ErrorIs(t, err, crierrors.ErrSecurityProfileInvalid)
	require.LessOrEqual(t, len(data)-r.Len(), limit+1)
	require.True(t, r.closed)
}

func TestSecurityProfileEmbeddedData(t *testing.T) {
	data := []byte(`{"defaultAction":"SCMP_ACT_ALLOW"}`)
	fetcher := remotes.FetcherFunc(func(context.Context, imagespec.Descriptor) (io.ReadCloser, error) {
		t.Fatal("embedded data must not trigger a blob request")
		return nil, nil
	})
	for _, desc := range []imagespec.Descriptor{
		{Data: data, Digest: digest.FromBytes(data), Size: 1},
		{Data: data, Digest: digest.FromString("wrong"), Size: int64(len(data))},
	} {
		_, err := fetchProfileBlob(t.Context(), fetcher, desc, profilestore.MaxSize)
		require.ErrorIs(t, err, crierrors.ErrSecurityProfileInvalid)
	}
}
