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
	"errors"
	"io"
	"math"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// countingReader counts zero-length reads, which SendStream makes only after accepting a
// zero credit.
type countingReader struct {
	r         io.Reader
	zeroReads atomic.Int32
}

func (c *countingReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		c.zeroReads.Add(1)
	}
	return c.r.Read(p)
}

func TestAddCredit(t *testing.T) {
	for _, tc := range []struct {
		remaining int64
		update    int32
		want      int64
	}{
		{0, windowSize, windowSize},
		{math.MaxInt32 - 1, 1, math.MaxInt32},
		{math.MaxInt32, math.MaxInt32, math.MaxInt32},
	} {
		if got := addCredit(tc.remaining, tc.update); got != tc.want {
			t.Errorf("addCredit(%d, %d) = %d, want %d", tc.remaining, tc.update, got, tc.want)
		}
	}
}

func TestWriteByteStreamWindowUpdates(t *testing.T) {
	const payload = "transfer-byte-stream-payload"
	for _, tc := range []struct {
		name    string
		updates []int32
		wantN   int
		wantErr error
	}{
		{"negative then valid credit", []int32{-1, int32(len(payload))}, len(payload), nil},
		{"zero then valid credit", []int32{0, int32(len(payload))}, len(payload), nil},
		{"two max credits", []int32{math.MaxInt32, math.MaxInt32}, len(payload), nil},
		{"credit for part of the payload", []int32{6}, 6, io.ErrShortWrite},
		{"only invalid updates", []int32{-1, 0}, 0, io.ErrShortWrite},
		{"no updates", nil, 0, io.ErrShortWrite},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer := newScriptedStream(tc.updates)
			w := WriteByteStream(t.Context(), peer)

			var n int
			var err error
			done := make(chan struct{})
			go func() {
				defer close(done)
				// Write only after the receive goroutine has applied every update.
				<-w.(*writeByteStream).recvDone
				n, err = w.Write([]byte(payload))
			}()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("Write did not return")
			}
			if n != tc.wantN || !errors.Is(err, tc.wantErr) {
				t.Fatalf("Write = (%d, %v), want (%d, %v)", n, err, tc.wantN, tc.wantErr)
			}
			if got, want := string(peer.received()), payload[:tc.wantN]; got != want {
				t.Fatalf("peer received %q, want %q", got, want)
			}
		})
	}
}

func TestSendStreamWindowUpdates(t *testing.T) {
	const payload = "transfer-send-stream-payload"
	for _, tc := range []struct {
		name    string
		updates []int32
		wantN   int
	}{
		{"negative then valid credit", []int32{-1, int32(len(payload))}, len(payload)},
		{"zero then valid credit", []int32{0, int32(len(payload))}, len(payload)},
		{"credit for part of the payload", []int32{6}, 6},
		{"only invalid updates", []int32{-1, 0}, 0},
		{"no updates", nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer := newScriptedStream(tc.updates)
			cr := &countingReader{r: strings.NewReader(payload)}
			SendStream(t.Context(), cr, peer)
			select {
			case <-peer.closed:
			case <-time.After(5 * time.Second):
				t.Fatal("SendStream did not close the stream")
			}
			if got, want := string(peer.received()), payload[:tc.wantN]; got != want {
				t.Fatalf("peer received %q, want %q", got, want)
			}
			if z := cr.zeroReads.Load(); z != 0 {
				t.Fatalf("SendStream made %d zero-length reads", z)
			}
		})
	}
}

// TestSendStreamLargeCreditDelivers sends two max credits with a read between them, then
// closes the window while credit is left. synctest fixes that order.
func TestSendStreamLargeCreditDelivers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		payload := strings.Repeat("a", 3*maxRead)
		peer := newScriptedStream([]int32{math.MaxInt32, math.MaxInt32})
		r, w := io.Pipe()
		defer r.Close()
		SendStream(t.Context(), r, peer)

		// write returns once SendStream has read s and is blocked in its next Read.
		write := func(s string) {
			go func() { _, _ = w.Write([]byte(s)) }()
			synctest.Wait()
		}
		synctest.Wait() // first credit taken; the second is waiting on the window channel
		write(payload[:maxRead])
		write(payload[maxRead:])
		w.Close()
		synctest.Wait()

		if got := peer.received(); string(got) != payload {
			t.Fatalf("peer received %d bytes, want %d", len(got), len(payload))
		}
	})
}
