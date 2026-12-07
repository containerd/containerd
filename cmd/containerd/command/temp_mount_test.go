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

package command

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSetupTempMountLocationWithOps(t *testing.T) {
	t.Run("retries isolation after successful cleanup", func(t *testing.T) {
		var calls []string
		err := setupTempMountLocationWithOps(
			t.Context(),
			"/var/lib/containerd/tmpmounts",
			func(loc string) error {
				calls = append(calls, "set")
				assert.Equal(t, "/var/lib/containerd/tmpmounts", loc)
				return nil
			},
			func(flags int) ([]error, error) {
				calls = append(calls, "cleanup")
				assert.Equal(t, 0, flags)
				return nil, nil
			},
		)
		require.NoError(t, err)
		assert.Equal(t, []string{"set", "cleanup", "set"}, calls, "must retry SetTempMountLocation once after clean CleanupTempMounts")
	})

	t.Run("retry setLocation error is non-fatal", func(t *testing.T) {
		var calls []string
		err := setupTempMountLocationWithOps(
			t.Context(),
			"/var/lib/containerd/tmpmounts",
			func(string) error {
				calls = append(calls, "set")
				if len(calls) > 1 {
					return errors.New("retry failed")
				}
				return nil
			},
			func(int) ([]error, error) {
				calls = append(calls, "cleanup")
				return nil, nil
			},
		)
		require.NoError(t, err)
		assert.Equal(t, []string{"set", "cleanup", "set"}, calls)
	})

	t.Run("skips retry when cleanup returns error or warnings", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			warnings []error
			err      error
		}{
			{name: "cleanup error", err: errors.New("mountinfo failed")},
			{name: "cleanup warning", warnings: []error{errors.New("ebusy")}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var calls []string
				err := setupTempMountLocationWithOps(
					t.Context(),
					"/var/lib/containerd/tmpmounts",
					func(string) error { calls = append(calls, "set"); return nil },
					func(int) ([]error, error) { calls = append(calls, "cleanup"); return tc.warnings, tc.err },
				)
				require.NoError(t, err)
				assert.Equal(t, []string{"set", "cleanup"}, calls)
			})
		}
	})

	t.Run("initial setLocation error aborts without cleanup", func(t *testing.T) {
		var cleanupCalls int
		err := setupTempMountLocationWithOps(
			t.Context(),
			"/var/lib/containerd/tmpmounts",
			func(string) error { return errors.New("mkdir failed") },
			func(int) ([]error, error) { cleanupCalls++; return nil, nil },
		)
		require.Error(t, err)
		assert.Equal(t, 0, cleanupCalls)
	})
}
