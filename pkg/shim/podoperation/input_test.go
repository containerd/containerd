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

package podoperation

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/errdefs"
	"github.com/stretchr/testify/require"
)

func TestRestoreInputOwnershipExcludesSuppliedPathsAndOtherDaemons(t *testing.T) {
	ctx := With(namespaces.WithNamespace(t.Context(), "testing"), Restore, "restore")
	firstRoot, secondRoot := t.TempDir(), t.TempDir()
	input, err := CreateCheckpointInput(ctx, firstRoot+"/", "container")
	require.NoError(t, err)
	other, err := CreateCheckpointInput(ctx, secondRoot, "container")
	require.NoError(t, err)
	owned, err := OwnsCheckpointInput(ctx, input, "container")
	require.NoError(t, err)
	require.False(t, owned, "a marker alone cannot transfer a caller-supplied path")
	transferred := WithCheckpointInput(ctx, input)
	owned, err = OwnsCheckpointInput(transferred, input, "container")
	require.NoError(t, err)
	require.True(t, owned)
	supplied := t.TempDir()
	require.NoError(t, MarkCheckpointInput(ctx, supplied, "container"))
	owned, err = OwnsCheckpointInput(ctx, supplied, "container")
	require.NoError(t, err)
	require.False(t, owned)
	require.NoError(t, CleanupCheckpointInputs(ctx, firstRoot, Operation{Kind: Restore, ID: "restore"}))
	require.NoDirExists(t, input)
	require.DirExists(t, other, "same operation ID in another daemon has separate ownership")
	require.DirExists(t, supplied)
}

func TestRestoreInputChecksBindingAndReplacesArchiveMarker(t *testing.T) {
	ctx := With(namespaces.WithNamespace(t.Context(), "testing"), Restore, "restore")
	input, err := CreateCheckpointInput(ctx, t.TempDir(), "container")
	require.NoError(t, err)
	transferred := WithCheckpointInput(ctx, input)
	_, err = OwnsCheckpointInput(transferred, input, "different-container")
	require.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
	require.NoError(t, os.WriteFile(filepath.Join(input, checkpointInputOwnerFile), []byte(`{"kind":"restore","id":"captured-operation","namespace":"testing","containerID":"old-container"}`), 0600))
	_, err = OwnsCheckpointInput(transferred, input, "container")
	require.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
	require.NoError(t, MarkCheckpointInput(ctx, input, "container"))
	owned, err := OwnsCheckpointInput(transferred, input, "container")
	require.NoError(t, err)
	require.True(t, owned)
	_, err = OwnsCheckpointInput(WithCheckpointInput(ctx, filepath.Join(input, "different")), input, "container")
	require.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
}
