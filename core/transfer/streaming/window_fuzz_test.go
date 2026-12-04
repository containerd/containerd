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
	"context"
	"io"
	"math"
	"sync"
	"testing"
	"time"

	transferapi "github.com/containerd/containerd/api/types/transfer"
	"github.com/containerd/typeurl/v2"
)

// scriptedStream returns updates from Recv, then io.EOF, and records the data sent to it.
type scriptedStream struct {
	updates []int32
	pos     int
	closed  chan struct{}

	mu   sync.Mutex
	sent []byte
}

func newScriptedStream(updates []int32) *scriptedStream {
	return &scriptedStream{updates: updates, closed: make(chan struct{})}
}

func (s *scriptedStream) Recv() (typeurl.Any, error) {
	if s.pos >= len(s.updates) {
		return nil, io.EOF
	}
	u := s.updates[s.pos]
	s.pos++
	return typeurl.MarshalAny(&transferapi.WindowUpdate{Update: u})
}

func (s *scriptedStream) Send(a typeurl.Any) error {
	v, err := typeurl.UnmarshalAny(a)
	if err != nil {
		return err
	}
	if d, ok := v.(*transferapi.Data); ok {
		s.mu.Lock()
		s.sent = append(s.sent, d.Data...)
		s.mu.Unlock()
	}
	return nil
}

func (s *scriptedStream) Close() error {
	close(s.closed)
	return nil
}

func (s *scriptedStream) received() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return bytes.Clone(s.sent)
}

// windowPalette holds the edge-case window updates that fuzz input bytes map to.
var windowPalette = []int32{
	-1, 0, 1, 2, maxRead - 1, maxRead, maxRead + 1,
	math.MaxInt32, math.MaxInt32 - 1, math.MinInt32, math.MinInt32 + 1, -maxRead,
}

func updatesFromBytes(b []byte) []int32 {
	u := make([]int32, 0, len(b))
	for _, x := range b {
		u = append(u, windowPalette[int(x)%len(windowPalette)])
	}
	return u
}

func driveWriteByteStream(ctx context.Context, updates []int32, payload []byte) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
	defer cancel()
	w := WriteByteStream(ctx, newScriptedStream(updates))
	_, _ = w.Write(payload)
}

// driveSendStream waits until SendStream's send goroutine returns and closes the stream.
func driveSendStream(ctx context.Context, updates []int32, payload []byte) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
	defer cancel()
	s := newScriptedStream(updates)
	SendStream(ctx, bytes.NewReader(payload), s)
	<-s.closed
}

// FuzzWindowUpdates sends update sequences built from windowPalette to both send paths.
func FuzzWindowUpdates(f *testing.F) {
	f.Add([]byte{0}, []byte("layer-bytes"))                                  // {-1}
	f.Add([]byte{7, 7}, []byte("payload"))                                   // {MaxInt32, MaxInt32}
	f.Add([]byte{7, 4, 7}, bytes.Repeat([]byte("a"), 3*maxRead))             // would overflow an int32 after a read
	f.Add([]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}, bytes.Repeat([]byte{9}, 8)) // mixed

	// TODO: use f.Context() once github.com/AdamKorcz/go-118-fuzz-build/testing is updated.
	// see https://github.com/containerd/containerd/pull/13022#discussion_r2937038804
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.Fuzz(func(_ *testing.T, control, payload []byte) {
		updates := updatesFromBytes(control)
		driveWriteByteStream(ctx, updates, payload)
		driveSendStream(ctx, updates, payload)
	})
}
