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
	"errors"
	"fmt"
	"io/fs"
	"testing"

	"github.com/containerd/errdefs"
	"github.com/containerd/errdefs/pkg/errgrpc"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/containerd/containerd/v2/internal/unpackerr"
)

func TestRedactErrorGRPCRoundTrip(t *testing.T) {
	layer := digest.FromString("layer")
	prefix := "failed to extract layer " + layer.String() + ": "
	failure := func(cause error) error {
		return layerError(t.Context(), "failed to extract layer", layer, cause)
	}
	file := failure(&fs.PathError{Op: "open", Path: "/srv/private/entry", Err: fs.ErrPermission})
	plain := failure(errors.New("open /srv/private/file"))
	other := failure(errors.New("mount /srv/private/other"))
	classified := failure(fmt.Errorf("stat /srv/private: %w", errdefs.ErrNotFound))
	proxy := failure(errgrpc.ToNative(status.Error(codes.PermissionDenied, "open /srv/private/entry")))
	joined := errors.Join(file, plain)
	for _, tc := range []struct {
		description string
		err         error
		code        codes.Code
		expected    string
	}{
		{"single", file, codes.Unknown, prefix + "permission denied"},
		{"joined", joined, codes.Unknown, prefix + "permission denied\n" + prefix + "unpack failed"},
		{"wrapped join", fmt.Errorf("pull: %w", joined), codes.Unknown, "pull: " + prefix + "permission denied\n" + prefix + "unpack failed"},
		{"terminal causes", errors.Join(plain, other), codes.Unknown, prefix + "unpack failed\n" + prefix + "unpack failed"},
		{"proxy", errors.Join(plain, proxy), codes.PermissionDenied, prefix + "unpack failed\n" + prefix + "permission denied"},
		{"cancellation first", errors.Join(context.Canceled, classified), codes.Canceled, "context canceled\n" + prefix + "not found"},
		{"classification first", errors.Join(classified, context.Canceled), codes.NotFound, prefix + "not found\ncontext canceled"},
	} {
		t.Run(tc.description, func(t *testing.T) {
			wire := unpackerr.ToGRPC(tc.err)
			st := status.Convert(wire)
			require.Equal(t, tc.code, st.Code())
			require.Equal(t, tc.expected, st.Message())
			require.Empty(t, st.Proto().Details)
			native := errgrpc.ToNative(wire)
			require.Contains(t, native.Error(), tc.expected)
			require.NotContains(t, native.Error(), "/srv")
		})
	}
}

func TestUnrelatedGRPCErrors(t *testing.T) {
	require.NoError(t, unpackerr.ToGRPC(nil))
	for _, tc := range []struct {
		description string
		expected    error
	}{
		{"URL with port", errors.New("Get https://registry.example:5000/data/blob: connection refused")},
		{"metadata", errors.New("application/vnd.oci.image.layer.v1.tar+gzip sha256:abc")},
		{"relative path", errors.New("tar: snapshots/17/fs/etc/passwd: cannot open")},
		{"unrelated join", errors.Join(errdefs.ErrNotFound, errdefs.ErrUnavailable)},
	} {
		t.Run(tc.description, func(t *testing.T) {
			require.Equal(t, status.Convert(errgrpc.ToGRPC(tc.expected)).Proto(), status.Convert(unpackerr.ToGRPC(tc.expected)).Proto())
		})
	}
}
