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

package plugin

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPrefetchFileReadsEntireFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "meta.db")
	data := bytes.Repeat([]byte{0xA5}, 3*prefetchBufferSize+1234)
	require.NoError(t, os.WriteFile(path, data, 0o600))

	read, _, err := prefetchFile(t.Context(), path)
	require.NoError(t, err)
	require.Equal(t, int64(len(data)), read)
}

func TestPrefetchFileSkipsMissingFile(t *testing.T) {
	read, _, err := prefetchFile(t.Context(), filepath.Join(t.TempDir(), "missing.db"))
	require.NoError(t, err)
	require.Zero(t, read)
}

func TestPrefetchFileSkipsEmptyFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "meta.db")
	require.NoError(t, os.WriteFile(path, nil, 0o600))

	read, _, err := prefetchFile(t.Context(), path)
	require.NoError(t, err)
	require.Zero(t, read)
}

func TestPrefetchFileSkipsNonRegularFile(t *testing.T) {
	// A directory is neither empty nor missing but is not a regular file,
	// so the prefetch must skip it instead of opening it.
	read, _, err := prefetchFile(t.Context(), t.TempDir())
	require.NoError(t, err)
	require.Zero(t, read)
}

func TestPrefetchFileStopsOnCanceledContext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "meta.db")
	require.NoError(t, os.WriteFile(path, bytes.Repeat([]byte{0xA5}, 8*prefetchBufferSize), 0o600))

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	read, _, err := prefetchFile(ctx, path)
	require.ErrorIs(t, err, context.Canceled)
	require.Less(t, read, int64(8*prefetchBufferSize))
}
