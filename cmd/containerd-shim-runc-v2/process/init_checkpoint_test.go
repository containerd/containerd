//go:build !windows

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

package process

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCheckpointDumpLogOwnership(t *testing.T) {
	work, bundle := t.TempDir(), t.TempDir()
	workLog := filepath.Join(work, "dump.log")
	bundleLog := filepath.Join(bundle, "criu-dump.log")
	require.NoError(t, os.WriteFile(workLog, []byte("synthetic"), 0o600))

	failure := errors.New("dump failed")

	err := checkpointDumpError(t.Context(), failure, bundle, work, true)
	require.ErrorContains(t, err, workLog)
	require.NoFileExists(t, bundleLog)

	err = checkpointDumpError(t.Context(), failure, bundle, work, false)
	require.ErrorContains(t, err, bundleLog)
	data, err := os.ReadFile(bundleLog)
	require.NoError(t, err)
	require.Equal(t, "synthetic", string(data))
}
