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

package compression

import (
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/sys/userns"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/containerd/containerd/v2/pkg/testutil"
)

// runLines runs a program with runDecompressor, and returns the lines that it
// prints.
func runLines(t *testing.T, name string, args ...string) []string {
	t.Helper()
	out, err := runDecompressor(t.Context(), strings.NewReader("input"), name, args...)
	require.NoError(t, err)
	b, err := io.ReadAll(out)
	require.NoError(t, err)
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

func TestRunDecompressorUnprivileged(t *testing.T) {
	testutil.RequiresRoot(t)
	if userns.RunningInUserNS() {
		t.Skip("the user ID may not be mapped")
	}

	out := runLines(t, "sh", "-c", `
id -u
id -G
grep CapEff /proc/self/status
grep CapBnd /proc/self/status
grep NoNewPrivs /proc/self/status
readlink /proc/self/ns/ipc
readlink /proc/self/ns/net
readlink /proc/self/ns/pid
cat
`)
	require.Len(t, out, 9)
	assert.Equal(t, strconv.Itoa(defaultUnprivilegedID), out[0])
	assert.Equal(t, strconv.Itoa(defaultUnprivilegedID), out[1])
	assert.Equal(t, "CapEff:\t0000000000000000", out[2])
	assert.Equal(t, "CapBnd:\t0000000000000000", out[3])
	assert.Equal(t, "NoNewPrivs:\t1", out[4])
	for i, ns := range []string{"ipc", "net", "pid"} {
		current, err := os.Readlink("/proc/self/ns/" + ns)
		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(out[5+i], ns+":"), out[5+i])
		assert.NotEqual(t, current, out[5+i])
	}
	assert.Equal(t, "input", out[8])
}

func TestRunDecompressorThreads(t *testing.T) {
	testutil.RequiresRoot(t)

	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			assert.Equal(t, []string{"input"}, runLines(t, "cat"))
		})
	}
	wg.Wait()

	// The restricted threads end, and the other threads keep their attributes.
	assert.Eventually(t, func() bool {
		files, err := filepath.Glob("/proc/self/task/*/status")
		if err != nil || len(files) == 0 {
			return false
		}
		for _, f := range files {
			status, err := os.ReadFile(f)
			if err == nil && !strings.Contains(string(status), "NoNewPrivs:\t0") {
				return false
			}
		}
		return true
	}, 10*time.Second, 10*time.Millisecond)
}

func TestRunDecompressorID(t *testing.T) {
	testutil.RequiresRoot(t)
	if userns.RunningInUserNS() {
		t.Skip("the user ID may not be mapped")
	}

	for value, expected := range map[string]string{
		"":     strconv.Itoa(defaultUnprivilegedID),
		"1234": "1234",
		"0":    "0",
		"abc":  strconv.Itoa(defaultUnprivilegedID),
	} {
		t.Setenv(unprivilegedIDEnv, value)
		assert.Equal(t, []string{expected}, runLines(t, "id", "-u"), value)
	}
}

func TestRunDecompressorFallback(t *testing.T) {
	testutil.RequiresRoot(t)

	// Only root can access the program.
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o700))
	name := filepath.Join(dir, "decompress")
	require.NoError(t, os.WriteFile(name, []byte("#!/bin/sh\nid -u\ncat\n"), 0o755))

	assert.Equal(t, []string{"0", "input"}, runLines(t, name))
}
