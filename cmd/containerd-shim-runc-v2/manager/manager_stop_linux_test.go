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

package manager

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/pkg/shim"
)

// TestStop runs Stop the way containerd runs "delete": the bundle may be
// reported with -bundle, the cwd may be the bundle, and the bundle may already
// be gone. A stand-in runc records the arguments it receives.
func TestStop(t *testing.T) {
	const (
		id          = "test-container"
		namespace   = "k8s.io"
		defaultRoot = "/run/containerd/runc/" + namespace
	)

	exitTime := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	for _, tc := range []struct {
		name         string
		opts         string // "bundle" (default), "empty", or "missing"
		bundleArg    string // overrides the -bundle value
		bundleName   string // bundle directory basename; defaults to id
		bundleSuffix string // appended to the -bundle path
		removeBundle bool
		optionsJSON  string
		initPid      string
		exitJSON     string
		wantRoot     string
		wantPid      int
		wantStatus   int
		wantExitedAt time.Time
	}{
		{
			name:        "bundle_present",
			optionsJSON: `{"root":"/custom-runc-root"}`,
			initPid:     "1234",
			wantRoot:    "/custom-runc-root/" + namespace,
			wantPid:     1234,
			wantStatus:  128 + int(unix.SIGKILL),
		},
		{
			name:         "bundle_present_trailing_slash",
			bundleSuffix: "/",
			optionsJSON:  `{"root":"/trailing-slash-root"}`,
			initPid:      "1234",
			wantRoot:     "/trailing-slash-root/" + namespace,
			wantPid:      1234,
			wantStatus:   128 + int(unix.SIGKILL),
		},
		{
			name:        "bundle_basename_differs_from_id",
			bundleName:  "alias",
			optionsJSON: `{"root":"/alias-root"}`,
			initPid:     "2345",
			wantRoot:    "/alias-root/" + namespace,
			wantPid:     2345,
			wantStatus:  128 + int(unix.SIGKILL),
		},
		{
			name:       "missing_options",
			initPid:    "3456",
			wantRoot:   defaultRoot,
			wantPid:    3456,
			wantStatus: 128 + int(unix.SIGKILL),
		},
		{
			name:        "invalid_options_still_deletes",
			optionsJSON: "{",
			initPid:     "3456",
			wantRoot:    defaultRoot,
			wantPid:     3456,
			wantStatus:  128 + int(unix.SIGKILL),
		},
		{
			name:        "relative_bundle_uses_cwd",
			bundleArg:   filepath.Join("state", namespace, id),
			optionsJSON: `{"root":"/relative-root"}`,
			initPid:     "6789",
			wantRoot:    "/relative-root/" + namespace,
			wantPid:     6789,
			wantStatus:  128 + int(unix.SIGKILL),
		},
		{
			name:         "recorded_exit_status",
			optionsJSON:  `{"root":"/exit-root"}`,
			initPid:      "9999",
			exitJSON:     `{"Timestamp":"2026-01-02T03:04:05Z","Pid":4321,"Status":7}`,
			wantRoot:     "/exit-root/" + namespace,
			wantPid:      4321,
			wantStatus:   7,
			wantExitedAt: exitTime,
		},
		{
			name:         "bundle_removed",
			removeBundle: true,
			optionsJSON:  `{"root":"/removed-root"}`,
			initPid:      "1234",
			wantRoot:     defaultRoot,
			wantPid:      0,
			wantStatus:   128 + int(unix.SIGKILL),
		},
		{
			name:        "empty_bundle_falls_back_to_cwd",
			opts:        "empty",
			bundleName:  "alias",
			optionsJSON: `{"root":"/fallback-root"}`,
			initPid:     "4567",
			wantRoot:    "/fallback-root/" + namespace,
			wantPid:     4567,
			wantStatus:  128 + int(unix.SIGKILL),
		},
		{
			name:        "missing_opts_falls_back_to_cwd",
			opts:        "missing",
			bundleName:  "alias",
			optionsJSON: `{"root":"/fallback-root"}`,
			initPid:     "5678",
			wantRoot:    "/fallback-root/" + namespace,
			wantPid:     5678,
			wantStatus:  128 + int(unix.SIGKILL),
		},
		{
			name:         "bundle_removed_relative_bundle",
			bundleArg:    filepath.Join("state", namespace, id),
			removeBundle: true,
			optionsJSON:  `{"root":"/removed-relative-root"}`,
			initPid:      "1234",
			wantRoot:     defaultRoot,
			wantPid:      0,
			wantStatus:   128 + int(unix.SIGKILL),
		},
		{
			name:         "bundle_removed_empty_bundle",
			opts:         "empty",
			removeBundle: true,
			wantRoot:     defaultRoot,
			wantPid:      0,
			wantStatus:   128 + int(unix.SIGKILL),
		},
		{
			name:         "bundle_removed_missing_opts",
			opts:         "missing",
			removeBundle: true,
			wantRoot:     defaultRoot,
			wantPid:      0,
			wantStatus:   128 + int(unix.SIGKILL),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			bundleName := tc.bundleName
			if bundleName == "" {
				bundleName = id
			}
			bundle := filepath.Join(root, bundleName)
			require.NoError(t, os.Mkdir(bundle, 0o700))
			if tc.optionsJSON != "" {
				require.NoError(t, os.WriteFile(filepath.Join(bundle, "options.json"), []byte(tc.optionsJSON), 0o600))
			}
			if tc.initPid != "" {
				require.NoError(t, os.WriteFile(filepath.Join(bundle, "init.pid"), []byte(tc.initPid), 0o600))
			}
			if tc.exitJSON != "" {
				require.NoError(t, os.WriteFile(filepath.Join(bundle, "exit.json"), []byte(tc.exitJSON), 0o600))
			}

			binDir := filepath.Join(root, "bin")
			require.NoError(t, os.Mkdir(binDir, 0o700))
			argsFile := filepath.Join(root, "args")
			require.NoError(t, os.WriteFile(filepath.Join(binDir, "runc"), []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$RUNC_ARGS_FILE\"\n"), 0o700))
			t.Setenv("RUNC_ARGS_FILE", argsFile)
			t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

			t.Chdir(bundle)
			if tc.removeBundle {
				require.NoError(t, os.RemoveAll(bundle))
			}

			ctx := namespaces.WithNamespace(t.Context(), namespace)
			bundleArg := bundle + tc.bundleSuffix
			if tc.bundleArg != "" {
				bundleArg = tc.bundleArg
			}
			switch tc.opts {
			case "empty":
				ctx = context.WithValue(ctx, shim.OptsKey{}, shim.Opts{})
			case "missing":
			default:
				ctx = context.WithValue(ctx, shim.OptsKey{}, shim.Opts{BundlePath: bundleArg})
			}

			ss, err := manager{}.Stop(ctx, id)
			require.NoError(t, err)
			assert.Equal(t, tc.wantStatus, ss.ExitStatus)
			assert.Equal(t, tc.wantPid, ss.Pid)
			if !tc.wantExitedAt.IsZero() {
				assert.Equal(t, tc.wantExitedAt, ss.ExitedAt)
			}

			argsData, err := os.ReadFile(argsFile)
			require.NoError(t, err)
			args := strings.Split(strings.TrimSuffix(string(argsData), "\n"), "\n")
			assert.Equal(t, []string{
				"--root", tc.wantRoot,
				"--log-format", "json",
				"delete", "--force", id,
			}, args)
		})
	}
}
