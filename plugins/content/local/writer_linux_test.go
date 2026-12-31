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

package local

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/assert"
	"golang.org/x/sys/unix"
)

func TestWriterWriteback(t *testing.T) {
	fp, err := os.Create(filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer fp.Close()

	type span struct{ offset, length int64 }
	var calls []span
	original := syncFileRange
	defer func() { syncFileRange = original }()
	syncFileRange = func(fd int, offset, length int64, flags int) error {
		assert.Equal(t, int(fp.Fd()), fd)
		assert.Equal(t, unix.SYNC_FILE_RANGE_WRITE, flags)
		calls = append(calls, span{offset, length})
		return unix.ENOSYS // Writeback is best-effort.
	}

	const interval = 32 << 20
	w := &writer{fp: fp, offset: interval - 2, digester: digest.Canonical.Digester()}
	write := func(chunk string) {
		t.Helper()
		n, err := w.Write([]byte(chunk))
		assert.NoError(t, err)
		assert.Equal(t, len(chunk), n)
	}
	write("a")
	assert.Empty(t, calls)
	write("b")
	assert.Equal(t, []span{{0, interval}}, calls)
	write("cd")
	assert.Equal(t, int64(interval+2), w.offset)
	assert.Equal(t, digest.FromString("abcd"), w.Digest())
	assert.Equal(t, []span{{0, interval}}, calls)

	// A single large write can complete multiple ranges and leave a partial tail.
	w.offset += 2 * interval
	w.maybeWriteback(2*interval, unix.EIO)
	assert.Len(t, calls, 1)
	w.maybeWriteback(2*interval, nil)
	assert.Equal(t, []span{{0, interval}, {interval, 2 * interval}}, calls)
}
