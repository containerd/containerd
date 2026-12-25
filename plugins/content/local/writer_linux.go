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
	"runtime"

	"golang.org/x/sys/unix"
)

var syncFileRange = unix.SyncFileRange

// maybeWriteback starts writeback for newly completed ranges so disk I/O can overlap ingestion.
func (w *writer) maybeWriteback(n int, err error) {
	const interval = 32 << 20 // 32 MiB
	if err != nil {
		return
	}

	prev := (w.offset - int64(n)) / interval
	curr := w.offset / interval
	if prev == curr {
		return
	}

	_ = syncFileRange(int(w.fp.Fd()), prev*interval, (curr-prev)*interval, unix.SYNC_FILE_RANGE_WRITE)
	runtime.KeepAlive(w.fp)
}
