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

package sandbox

import (
	"context"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	api "github.com/containerd/containerd/api/services/sandbox/v1"
	apitypes "github.com/containerd/containerd/api/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/containerd/containerd/v2/core/sandbox"
)

// stubStore records the sandboxes it is asked to create and update.
type stubStore struct {
	sandbox.Store

	created []sandbox.Sandbox
	updated []sandbox.Sandbox
}

func (s *stubStore) Create(_ context.Context, sb sandbox.Sandbox) (sandbox.Sandbox, error) {
	s.created = append(s.created, sb)
	return sb, nil
}

func (s *stubStore) Update(_ context.Context, sb sandbox.Sandbox, _ ...string) (sandbox.Sandbox, error) {
	s.updated = append(s.updated, sb)
	return sb, nil
}

func TestStoreCreate(t *testing.T) {
	t.Run("forwards sandbox to store", func(t *testing.T) {
		store := &stubStore{}
		svc := &sandboxService{store: store}

		resp, err := svc.Create(nsCtx(), &api.StoreCreateRequest{
			Sandbox: &apitypes.Sandbox{SandboxID: "sb-1"},
		})
		require.NoError(t, err)
		assert.Equal(t, "sb-1", resp.GetSandbox().GetSandboxID())
		require.Len(t, store.created, 1)
		assert.Equal(t, "sb-1", store.created[0].ID)
	})

	t.Run("rejects request without sandbox", func(t *testing.T) {
		store := &stubStore{}
		svc := &sandboxService{store: store}

		_, err := svc.Create(nsCtx(), &api.StoreCreateRequest{})
		assert.Equal(t, codes.InvalidArgument, status.Code(err))
		assert.Empty(t, store.created)
	})
}

func TestStoreUpdate(t *testing.T) {
	t.Run("forwards sandbox to store", func(t *testing.T) {
		store := &stubStore{}
		svc := &sandboxService{store: store}

		resp, err := svc.Update(nsCtx(), &api.StoreUpdateRequest{
			Sandbox: &apitypes.Sandbox{SandboxID: "sb-1"},
			Fields:  []string{"labels"},
		})
		require.NoError(t, err)
		assert.Equal(t, "sb-1", resp.GetSandbox().GetSandboxID())
		require.Len(t, store.updated, 1)
		assert.Equal(t, "sb-1", store.updated[0].ID)
	})

	t.Run("rejects request without sandbox", func(t *testing.T) {
		store := &stubStore{}
		svc := &sandboxService{store: store}

		_, err := svc.Update(nsCtx(), &api.StoreUpdateRequest{Fields: []string{"labels"}})
		assert.Equal(t, codes.InvalidArgument, status.Code(err))
		assert.Empty(t, store.updated)
	})
}
