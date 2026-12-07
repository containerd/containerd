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
	"net"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/errdefs"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
)

type checkpointService struct {
	runtime.UnimplementedRuntimeServiceServer
	runtime.UnimplementedImageServiceServer
	initialized bool
	cancel      func(context.Context, *runtime.CheckpointPodRequest) (*runtime.CheckpointPodResponse, error)
}

func (s *checkpointService) IsInitialized() bool { return s.initialized }
func (s *checkpointService) CheckpointPod(ctx context.Context, r *runtime.CheckpointPodRequest) (*runtime.CheckpointPodResponse, error) {
	return s.cancel(ctx, r)
}

func TestCheckpointTraversesRegisteredService(t *testing.T) {
	for _, test := range []struct {
		name        string
		initialized bool
		backendErr  error
		code        codes.Code
	}{
		{name: "success", initialized: true},
		{name: "backend error", initialized: true, backendErr: errdefs.ErrFailedPrecondition, code: codes.FailedPrecondition},
		{name: "not initialized", code: codes.Unavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := make(chan *runtime.CheckpointPodRequest, 1)
			service := &checkpointService{initialized: test.initialized, cancel: func(ctx context.Context, request *runtime.CheckpointPodRequest) (*runtime.CheckpointPodResponse, error) {
				if namespace, _ := namespaces.Namespace(ctx); namespace != "k8s.io" {
					return nil, errors.New("CRI namespace was lost")
				}
				if _, ok := ctx.Deadline(); !ok {
					return nil, errors.New("cancellation deadline was lost")
				}
				calls <- request
				return &runtime.CheckpointPodResponse{}, test.backendErr
			}}
			listener := bufconn.Listen(1 << 20)
			server := grpc.NewServer()
			runtime.RegisterRuntimeServiceServer(server, NewService(service))
			t.Cleanup(server.Stop)
			go func() { _ = server.Serve(listener) }()
			connection, err := grpc.NewClient("passthrough:///runtime", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
				return listener.Dial()
			}))
			require.NoError(t, err)
			t.Cleanup(func() { _ = connection.Close() })
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			_, err = runtime.NewRuntimeServiceClient(connection).CheckpointPod(ctx, &runtime.CheckpointPodRequest{PodSandboxId: "source"})
			require.Equal(t, test.code, status.Code(err))
			if test.initialized {
				select {
				case request := <-calls:

					require.Equal(t, "source", request.PodSandboxId)
				default:
					t.Fatal("registered CRI service did not forward checkpoint")
				}
			} else {
				require.Empty(t, calls)
			}
		})
	}
}
