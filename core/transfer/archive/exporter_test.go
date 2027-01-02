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

package archive

import (
	"context"
	"errors"
	"io"
	"testing"
	"testing/synctest"

	"github.com/containerd/errdefs"
	"github.com/containerd/typeurl/v2"

	transfertypes "github.com/containerd/containerd/api/types/transfer"
	"github.com/containerd/containerd/v2/core/streaming"
)

func TestImageExportStreamExport(t *testing.T) {
	writeErr := errors.New("write failed")
	closeErr := errors.New("close failed")

	for _, tc := range []struct {
		name     string
		w        testWriter
		expected error
		closed   bool
	}{
		{name: "Success", closed: true},
		{name: "CloseFails", w: testWriter{closeErr: closeErr}, expected: closeErr, closed: true},
		{name: "WriteFails", w: testWriter{writeErr: writeErr}, expected: writeErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := NewImageExportStream(&tc.w, "").Export(t.Context(), nil, nil)
			if !errors.Is(err, tc.expected) {
				t.Errorf("unexpected error: %v, expected: %v", err, tc.expected)
			}
			if tc.w.closed != tc.closed {
				t.Errorf("unexpected closed: %v, expected: %v", tc.w.closed, tc.closed)
			}
		})
	}
}

func TestImageExportStreamWait(t *testing.T) {
	closeErr := errors.New("close failed")

	for _, tc := range []struct {
		name      string
		w         testWriter
		streamErr error
		expected  error
	}{
		{name: "Success", streamErr: io.EOF},
		{name: "CloseFails", w: testWriter{closeErr: closeErr}, streamErr: io.EOF, expected: closeErr},
		{name: "StreamBreaks", streamErr: errdefs.ErrUnavailable, expected: errdefs.ErrUnavailable},
		{name: "StreamCanceled", streamErr: context.Canceled, expected: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &testStream{recv: make(chan typeurl.Any), err: tc.streamErr}
			close(s.recv)

			es := NewImageExportStream(&tc.w, "")
			if _, err := es.MarshalAny(t.Context(), s); err != nil {
				t.Fatal(err)
			}
			if err := es.Wait(t.Context()); !errors.Is(err, tc.expected) {
				t.Errorf("unexpected error: %v, expected: %v", err, tc.expected)
			}
			if !tc.w.closed {
				t.Error("writer is not closed")
			}
		})
	}
}

func TestImageExportStreamWaitWithoutTransfer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		if err := NewImageExportStream(&testWriter{}, "").Wait(t.Context()); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	})
}

// TestImageExportStreamWriteFails verifies that the sender can finish after a failed write.
func TestImageExportStreamWriteFails(t *testing.T) {
	data, err := typeurl.MarshalAny(&transfertypes.Data{Data: []byte("data")})
	if err != nil {
		t.Fatal(err)
	}

	synctest.Test(t, func(t *testing.T) {
		s := &testStream{recv: make(chan typeurl.Any), err: io.EOF}
		w := &testWriter{writeErr: errors.New("write failed"), closeErr: errors.New("close failed")}
		es := NewImageExportStream(w, "")
		if _, err := es.MarshalAny(t.Context(), s); err != nil {
			t.Fatal(err)
		}
		s.recv <- data
		if err := es.Wait(t.Context()); !errors.Is(err, w.writeErr) {
			t.Errorf("unexpected error: %v, expected: %v", err, w.writeErr)
		}
		s.recv <- data
		close(s.recv)
	})
}

type testStream struct {
	recv chan typeurl.Any
	err  error
}

func (s *testStream) Create(context.Context, string) (streaming.Stream, error) {
	return s, nil
}

func (s *testStream) Send(typeurl.Any) error {
	return nil
}

func (s *testStream) Recv() (typeurl.Any, error) {
	a, ok := <-s.recv
	if !ok {
		return nil, s.err
	}
	return a, nil
}

func (s *testStream) Close() error {
	return nil
}

type testWriter struct {
	writeErr error
	closeErr error
	closed   bool
}

func (w *testWriter) Write(p []byte) (int, error) {
	if w.writeErr != nil {
		return 0, w.writeErr
	}
	return len(p), nil
}

func (w *testWriter) Close() error {
	w.closed = true
	return w.closeErr
}
