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

package v2

import (
	"testing"

	"github.com/containerd/containerd/v2/core/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCleanupAfterDeadShimIgnoresReusedID verifies that a late disconnect of an
// old shim does not act on a shim that reuses the ID.
func TestCleanupAfterDeadShimIgnoresReusedID(t *testing.T) {
	ctx, root, state := bundleDirs(t)
	const id = "reused"
	oldBundle, err := NewBundle(ctx, root, state, id, nil)
	require.NoError(t, err)
	newBundle := &Bundle{ID: id, Path: oldBundle.Path, Namespace: oldBundle.Namespace}

	rt := runtime.NewNSMap[ShimInstance]()
	cur := &shimTask{ShimInstance: &shim{bundle: newBundle}}
	require.NoError(t, rt.Add(ctx, cur))

	owned := cleanupAfterDeadShim(ctx, id, rt, nil, &binary{bundle: oldBundle})
	assert.False(t, owned)
	got, err := rt.Get(ctx, id)
	require.NoError(t, err)
	assert.Same(t, cur, got)
	assert.DirExists(t, oldBundle.Path)
}
