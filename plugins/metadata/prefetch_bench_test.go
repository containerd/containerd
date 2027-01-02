//go:build linux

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
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

// tmpfsMagic is the s_magic value statfs(2) reports for tmpfs. Dropping the
// page cache does not reclaim tmpfs pages, so benchmarks on tmpfs do not
// measure cold-cache behavior.
const tmpfsMagic = 0x01021994

// TestBoltOpenColdCacheBenchmark measures the cold-cache cost of bolt.Open on
// synthetic databases at the sizes reported in #14887, with and without the
// prefetch, using drop_caches between runs and getrusage(2) major-fault
// counts. It guards against regressions in the open-time walk that the
// prefetch exists for.
//
// It is skipped by default because it needs root to drop the node-wide page
// cache, and it must run on a physical (non-tmpfs) filesystem to produce
// cold-cache numbers. Run it with, for example:
//
//	CONTAINERD_BOLT_OPEN_BENCHMARK=/var/lib/containerd-bench \
//	    go test -run TestBoltOpenColdCacheBenchmark -v ./plugins/metadata/
func TestBoltOpenColdCacheBenchmark(t *testing.T) {
	dir := os.Getenv("CONTAINERD_BOLT_OPEN_BENCHMARK")
	if dir == "" {
		t.Skip("skipping: set CONTAINERD_BOLT_OPEN_BENCHMARK to a writable directory on a physical filesystem to run the cold-cache bolt.Open benchmark")
	}
	if os.Geteuid() != 0 {
		t.Skip("skipping: dropping the page cache requires root")
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		t.Skipf("skipping: cannot stat %s: %v", dir, err)
	} else if st.Type == tmpfsMagic {
		t.Logf("warning: %s is on tmpfs; drop_caches does not reclaim tmpfs pages, so the numbers are not cold-cache numbers", dir)
	}

	for _, target := range []int64{16 << 20, 48 << 20, 64 << 20} {
		t.Run(strconv.Itoa(int(target>>20))+"MiB", func(t *testing.T) {
			path := buildSyntheticDatabase(t, dir, target)

			dropPageCache(t)
			baseline := measureColdOpen(t, path, false)
			t.Logf("baseline size=%dMiB prefetch=%s open=%s total=%s majflt=%d",
				target>>20, baseline.prefetch, baseline.open, baseline.prefetch+baseline.open, baseline.majflt)

			dropPageCache(t)
			prefetched := measureColdOpen(t, path, true)
			t.Logf("prefetch size=%dMiB prefetch=%s open=%s total=%s majflt=%d",
				target>>20, prefetched.prefetch, prefetched.open, prefetched.prefetch+prefetched.open, prefetched.majflt)
		})
	}
}

// coldOpenResult holds one cold-cache open measurement: time spent in the
// prefetch, time spent in bolt.Open, and the major faults charged to this
// process in between.
type coldOpenResult struct {
	prefetch time.Duration
	open     time.Duration
	majflt   int64
}

// measureColdOpen opens path with the same NoFreelistSync option the metadata
// plugin uses, optionally running the prefetch first, and reports the
// durations and major-fault count of the whole attempt.
func measureColdOpen(t *testing.T, path string, prefetch bool) coldOpenResult {
	t.Helper()

	var before, after syscall.Rusage
	require.NoError(t, syscall.Getrusage(syscall.RUSAGE_SELF, &before))

	var result coldOpenResult
	if prefetch {
		_, d, _ := prefetchFile(t.Context(), path)
		result.prefetch = d
	}
	openStart := time.Now()
	db, err := bolt.Open(path, 0o644, &bolt.Options{NoFreelistSync: true})
	result.open = time.Since(openStart)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	require.NoError(t, syscall.Getrusage(syscall.RUSAGE_SELF, &after))
	result.majflt = after.Majflt - before.Majflt
	return result
}

// buildSyntheticDatabase creates a bbolt database filled to at least target
// bytes, using the NoFreelistSync option the metadata plugin uses, and
// returns its path.
func buildSyntheticDatabase(t *testing.T, dir string, target int64) string {
	t.Helper()

	path := filepath.Join(dir, "bolt-open-bench-"+strconv.Itoa(int(target>>20))+"MiB.db")
	db, err := bolt.Open(path, 0o644, &bolt.Options{NoFreelistSync: true})
	require.NoError(t, err)
	defer db.Close()

	value := bytes.Repeat([]byte{0x5A}, 1024)
	var key int
	for {
		info, err := os.Stat(path)
		require.NoError(t, err)
		if info.Size() >= target {
			return path
		}
		require.NoError(t, db.Update(func(tx *bolt.Tx) error {
			b, err := tx.CreateBucketIfNotExists([]byte("bench"))
			if err != nil {
				return err
			}
			for i := 0; i < 1024; i++ {
				if err := b.Put([]byte(fmt.Sprintf("%08d", key)), value); err != nil {
					return err
				}
				key++
			}
			return nil
		}))
	}
}

// dropPageCache syncs dirty pages and then reclaims all clean page cache and
// slab objects, so the next open starts cold.
func dropPageCache(t *testing.T) {
	t.Helper()

	syscall.Sync()
	f, err := os.OpenFile("/proc/sys/vm/drop_caches", os.O_WRONLY, 0)
	require.NoError(t, err)
	defer f.Close()
	_, err = f.WriteString("3")
	require.NoError(t, err)
}
