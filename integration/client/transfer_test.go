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
	"fmt"
	"testing"

	"github.com/containerd/platforms"
	"github.com/google/uuid"

	containerd "github.com/containerd/containerd/v2/client"
	imagearchive "github.com/containerd/containerd/v2/core/images/archive"
	"github.com/containerd/containerd/v2/core/transfer/archive"
	"github.com/containerd/containerd/v2/core/transfer/image"
	"github.com/containerd/containerd/v2/pkg/namespaces"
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

func newImportExportEcho(ctx context.Context, client *containerd.Client, expected []byte) func(*testing.T) {
	return func(t *testing.T) {
		var testBuf closeBuffer
		err := client.Transfer(ctx, archive.NewImageImportStream(bytes.NewReader(expected), "application/octet-stream"), archive.NewImageExportStream(&testBuf, "application/octet-stream"))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(expected, testBuf.Bytes()) {
			t.Fatalf("Bytes did not match\n\tActual:   %v\n\tExpected: %v", displayBytes(testBuf.Bytes()), displayBytes(expected))
		}
	}
}

func TestTransferExport(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}

	namespace := uuid.New().String()
	client, err := newClient(t, address, containerd.WithDefaultNamespace(namespace))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	ctx, cancel := testContext(t)
	defer cancel()
	ctx = namespaces.WithNamespace(ctx, namespace)

	if _, err := client.Fetch(ctx, testImage, containerd.WithPlatform(platforms.DefaultString())); err != nil {
		t.Fatal(err)
	}

	var expected bytes.Buffer
	err = client.Export(ctx, &expected, imagearchive.WithImage(client.ImageService(), testImage), imagearchive.WithPlatform(platforms.DefaultStrict()))
	if err != nil {
		t.Fatal(err)
	}

	var actual closeBuffer
	if err := client.Transfer(ctx, image.NewStore(testImage), archive.NewImageExportStream(&actual, "")); err != nil {
		t.Fatal(err)
	}
	if !actual.closed {
		t.Error("writer is not closed")
	}
	if !bytes.Equal(expected.Bytes(), actual.Bytes()) {
		t.Errorf("archive of %d bytes does not match the expected %d bytes", actual.Len(), expected.Len())
	}
}

type closeBuffer struct {
	bytes.Buffer
	closed bool
}

func (b *closeBuffer) Close() error {
	b.closed = true
	return nil
}

func displayBytes(b []byte) string {
	if len(b) > 40 {
		skipped := len(b) - 20
		return fmt.Sprintf("%s...(skipped %d)...%s", b[:10], skipped, b[len(b)-10:])
	}
	return string(b)
}
