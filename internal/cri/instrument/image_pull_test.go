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

package instrument

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"testing"

	"github.com/containerd/errdefs"
	"github.com/containerd/errdefs/pkg/errgrpc"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/containerd/containerd/v2/internal/unpackerr"
)

type imagePullService struct {
	criService
	err error
}

func (s imagePullService) IsInitialized() bool { return true }

func (s imagePullService) PullImage(context.Context, *runtime.PullImageRequest) (*runtime.PullImageResponse, error) {
	return nil, s.err
}

func TestPullImageError(t *testing.T) {
	for _, tc := range []struct {
		description string
		cause       error
		expected    string
	}{
		{"joined unpack failures", errors.Join(unpackerr.New(errors.New("open /srv/a")), unpackerr.New(errors.New("stat /srv/b"))), "unpack failed\nunpack failed"},
		{"registry URL", &url.Error{Op: "Get", URL: "https://example.org/repo?key=value", Err: errors.New("unavailable")}, `Get "https://example.org/repo?key=%5BREDACTED%5D": unavailable`},
	} {
		t.Run(tc.description, func(t *testing.T) {
			svc := NewService(imagePullService{err: tc.cause})
			_, err := svc.PullImage(t.Context(), &runtime.PullImageRequest{Image: &runtime.ImageSpec{Image: "example.org/repo"}})
			require.Error(t, err)
			st := status.Convert(err)
			require.Equal(t, tc.expected, st.Message())
			require.Empty(t, st.Proto().Details)
		})
	}
}

func (s imagePullService) RunPodSandbox(context.Context, *runtime.RunPodSandboxRequest) (*runtime.RunPodSandboxResponse, error) {
	return nil, s.err
}

func TestRunPodSandboxError(t *testing.T) {
	joined := errors.Join(
		unpackerr.New(fmt.Errorf("open /srv/a: %w", errdefs.ErrPermissionDenied)),
		unpackerr.New(errors.New("stat /srv/b")),
	)
	unrelated := errors.Join(errdefs.ErrUnavailable, errors.New("sandbox controller stopped"))
	for _, tc := range []struct {
		description string
		cause       error
		expected    *status.Status
	}{
		{
			description: "joined pause image unpack failures",
			cause:       fmt.Errorf("failed to pull image %q: %w", "example.org/pause", joined),
			expected:    status.New(codes.PermissionDenied, "failed to pull image \"example.org/pause\": permission denied\nunpack failed"),
		},
		{
			description: "unrelated sandbox failure retains details",
			cause:       unrelated,
			expected:    status.Convert(errgrpc.ToGRPC(unrelated)),
		},
	} {
		t.Run(tc.description, func(t *testing.T) {
			svc := NewService(imagePullService{err: tc.cause})
			_, err := svc.RunPodSandbox(t.Context(), &runtime.RunPodSandboxRequest{})
			require.Error(t, err)
			require.Equal(t, tc.expected.Proto(), status.Convert(err).Proto())
		})
	}
}
