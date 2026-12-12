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
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestNewBundleReplacesLeftoverWithOpenFile verifies the failure of Delete on
// Windows for real: a file open in the bundle, as a shim that is still exiting
// has it, blocks the rename of the bundle until it is closed.
func TestNewBundleReplacesLeftoverWithOpenFile(t *testing.T) {
	ctx, root, state := bundleDirs(t)
	const id = "open-file"

	b, err := NewBundle(ctx, root, state, id, nil)
	require.NoError(t, err)
	open := filepath.Join(b.Path, "open")
	f, err := os.Create(open)
	require.NoError(t, err)
	defer f.Close()
	require.Error(t, b.Delete(), "the bundle must not be removable while a file in it is open")

	require.NoError(t, f.Close())
	_, err = newBundle(ctx, root, state, id, nil, true)
	require.NoError(t, err, "the leftover bundle should be replaced")
	assert.NoFileExists(t, open)
}
