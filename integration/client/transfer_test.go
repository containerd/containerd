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

package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	containerd "github.com/containerd/containerd/v2/client"
	imagearchive "github.com/containerd/containerd/v2/core/images/archive"
	"github.com/containerd/containerd/v2/core/transfer/archive"
	"github.com/containerd/containerd/v2/core/transfer/image"
	"github.com/containerd/platforms"
)

func TestTransferEcho(t *testing.T) {
	client, err := newClient(t, address)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	ctx, cancel := testContext(t)
	defer cancel()
	t.Run("ImportExportEchoBig", newImportExportEcho(ctx, client, bytes.Repeat([]byte("somecontent"), 17*1024)))
	t.Run("ImportExportEchoSmall", newImportExportEcho(ctx, client, []byte("somecontent")))
	t.Run("ImportExportEchoEmpty", newImportExportEcho(ctx, client, []byte("")))

}

func TestTransferImageExportCompletion(t *testing.T) {
	client, err := newClient(t, address)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	ctx, cancel := testContext(t)
	defer cancel()
	platform := platforms.DefaultStrict()
	// Other tests can discard the seed image's layers.
	fixture, err := client.Fetch(ctx, testImage, containerd.WithPlatformMatcher(platform))
	if err != nil {
		t.Fatalf("fetch export fixture: %v", err)
	}

	ctx, timeout := context.WithTimeout(ctx, 15*time.Second)
	defer timeout()

	var expected bytes.Buffer
	if err := client.Export(ctx, &expected,
		imagearchive.WithImage(client.ImageService(), fixture.Name),
		imagearchive.WithPlatform(platform),
	); err != nil {
		t.Fatalf("local export: %v", err)
	}

	writeStarted, allowWrite := make(chan struct{}), make(chan struct{})
	closeStarted, allowClose := make(chan struct{}), make(chan struct{})
	gate := func(started chan<- struct{}, allow <-chan struct{}) error {
		close(started)
		select {
		case <-allow:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	writer := &gatedExportWriter{
		beforeWrite: func() error { return gate(writeStarted, allowWrite) },
		beforeClose: func() error { return gate(closeStarted, allowClose) },
	}
	result := make(chan error, 1)
	go func() {
		source := image.NewStore("", image.WithExtraReference(fixture.Name))
		result <- client.Transfer(ctx, source, archive.NewImageExportStream(writer, ""))
	}()

	for _, stage := range []struct {
		name    string
		started <-chan struct{}
		allow   chan<- struct{}
	}{
		{name: "Write", started: writeStarted, allow: allowWrite},
		{name: "Close", started: closeStarted, allow: allowClose},
	} {
		select {
		case err := <-result:
			t.Fatalf("Transfer returned before destination %s: %v", stage.name, err)
		case <-ctx.Done():
			t.Fatalf("waiting for destination %s: %v", stage.name, ctx.Err())
		case <-stage.started:
		}
		select {
		case err := <-result:
			t.Fatalf("Transfer returned while destination %s was gated: %v", stage.name, err)
		default:
			close(stage.allow)
		}
	}

	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("Transfer returned an error: %v", err)
		}
	case <-ctx.Done():
		t.Fatalf("waiting for Transfer after destination closed: %v", ctx.Err())
	}
	if actual := writer.data.Bytes(); !bytes.Equal(expected.Bytes(), actual) {
		t.Fatalf("export differs from local archive: got %d bytes, want %d", len(actual), expected.Len())
	}
}

type gatedExportWriter struct {
	data        bytes.Buffer
	beforeWrite func() error
	beforeClose func() error
}

func (w *gatedExportWriter) Write(p []byte) (int, error) {
	if w.beforeWrite != nil {
		if err := w.beforeWrite(); err != nil {
			return 0, err
		}
		w.beforeWrite = nil
	}
	return w.data.Write(p)
}

func (w *gatedExportWriter) Close() error {
	return w.beforeClose()
}

func TestTransferExportDestinationError(t *testing.T) {
	client, err := newClient(t, address)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	destinationErr := errors.New("export destination failed")
	for _, tc := range []struct {
		name   string
		writer exportErrorWriter
		size   int
	}{
		{name: "write", writer: exportErrorWriter{writeErr: destinationErr}, size: 1},
		{name: "write with backpressure", writer: exportErrorWriter{writeErr: destinationErr}, size: 2 << 20},
		{name: "close", writer: exportErrorWriter{closeErr: destinationErr}, size: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := testContext(t)
			defer cancel()
			source := archive.NewImageImportStream(bytes.NewReader(make([]byte, tc.size)), "application/octet-stream")
			dest := archive.NewImageExportStream(tc.writer, "application/octet-stream")
			if err := client.Transfer(ctx, source, dest); !errors.Is(err, destinationErr) {
				t.Fatalf("Transfer() error = %v, want %v", err, destinationErr)
			}
		})
	}
}

type exportErrorWriter struct {
	writeErr error
	closeErr error
}

func (w exportErrorWriter) Write(p []byte) (int, error) {
	if w.writeErr != nil {
		return 0, w.writeErr
	}
	return len(p), nil
}

func (w exportErrorWriter) Close() error {
	return w.closeErr
}

func newImportExportEcho(ctx context.Context, client *containerd.Client, expected []byte) func(*testing.T) {
	return func(t *testing.T) {
		testBuf := newWaitBuffer()
		err := client.Transfer(ctx, archive.NewImageImportStream(bytes.NewReader(expected), "application/octet-stream"), archive.NewImageExportStream(testBuf, "application/octet-stream"))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(expected, testBuf.Bytes()) {
			t.Fatalf("Bytes did not match\n\tActual:   %v\n\tExpected: %v", displayBytes(testBuf.Bytes()), displayBytes(expected))
		}
	}
}

type WriteBytesCloser interface {
	io.WriteCloser
	Bytes() []byte
}

func newWaitBuffer() WriteBytesCloser {
	return &waitBuffer{
		Buffer: bytes.NewBuffer(nil),
		closed: make(chan struct{}),
	}
}

type waitBuffer struct {
	*bytes.Buffer
	closed chan struct{}
}

func (wb *waitBuffer) Close() error {
	select {
	case <-wb.closed:
	default:
		close(wb.closed)
	}
	return nil
}

func (wb *waitBuffer) Bytes() []byte {
	<-wb.closed
	return wb.Buffer.Bytes()
}

func displayBytes(b []byte) string {
	if len(b) > 40 {
		skipped := len(b) - 20
		return fmt.Sprintf("%s...(skipped %d)...%s", b[:10], skipped, b[len(b)-10:])
	}
	return string(b)
}
