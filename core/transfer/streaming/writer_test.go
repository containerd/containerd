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

package streaming

import (
	"bytes"
	"io"
	"sync"
	"testing"
)

func TestWriteByteStreamParallelWrites(t *testing.T) {
	rs, ws := pipeStream()
	w := WriteByteStream(t.Context(), ws)
	r := ReceiveStream(t.Context(), rs)

	// More than one window, so a write waits for credit partway through.
	const size = 3 * maxRead
	payloads := make([][]byte, 8)
	for i := range payloads {
		payloads[i] = bytes.Repeat([]byte{'a' + byte(i)}, size)
	}
	var wg sync.WaitGroup
	for _, p := range payloads {
		wg.Go(func() { w.Write(p) })
	}
	go func() {
		wg.Wait()
		w.Close()
	}()

	got, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	if want := len(payloads) * size; len(got) != want {
		t.Fatalf("received %d bytes, want %d", len(got), want)
	}
	for _, p := range payloads {
		if !bytes.Contains(got, p) {
			t.Fatalf("the bytes of the %q write are not contiguous", p[0])
		}
	}
}
