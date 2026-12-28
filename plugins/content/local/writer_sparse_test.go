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

package local

import (
	"bytes"
	"os"
	"syscall"
	"testing"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// TestWriterSparseZeroBuffers verifies that all-zero buffers are stored as
// holes while the logical byte stream (and therefore the content digest)
// remains identical. Large Kata VM checkpoint payloads are sparse byte
// streams whose logical size is mostly zero; materialising every zero block
// makes the content store disk-bound for every later read.
func TestWriterSparseZeroBuffers(t *testing.T) {
	ctx, _, cs, cleanup := contentStoreEnv(t)
	defer cleanup()

	const payload = 16 << 20 // 16 MiB logical
	// Real data at start and end, a large hole in the middle.
	want := make([]byte, payload)
	copy(want[:4096], bytes.Repeat([]byte{0xaa}, 4096))
	copy(want[payload-4096:], bytes.Repeat([]byte{0xbb}, 4096))
	expected := digest.FromBytes(want)

	cw, err := cs.Writer(ctx, content.WithRef("sparse"),
		content.WithDescriptor(ocispec.Descriptor{Size: payload, Digest: expected}))
	if err != nil {
		t.Fatal(err)
	}
	// Copy through a small buffer to model real streaming reads (the
	// content.Copy path and tar/gRPC readers deliver bounded chunks, not
	// the whole payload in a single Write).
	const chunk = 32 << 10
	for off := 0; off < payload; off += chunk {
		end := off + chunk
		if end > payload {
			end = payload
		}
		if _, err := cw.Write(want[off:end]); err != nil {
			t.Fatal(err)
		}
	}
	if err := cw.Commit(ctx, payload, expected); err != nil {
		t.Fatal(err)
	}

	// Content identity and logical length must be preserved.
	got, err := content.ReadBlob(ctx, cs, ocispec.Descriptor{Size: payload, Digest: expected})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(want, got) {
		t.Fatal("read-back payload differs from written bytes")
	}

	// The backing blob file must be allocated far below its logical size,
	// proving the zero regions became holes instead of written blocks.
	path := checkBlobPath(t, cs, expected)
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() != payload {
		t.Fatalf("logical size = %d, want %d", fi.Size(), payload)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		t.Skip("no syscall.Stat_t; cannot inspect allocated blocks")
	}
	allocated := int64(st.Blocks) * 512
	// Two 4KiB data regions plus filesystem overhead; far below the 16 MiB
	// logical size because the middle becomes holes.
	if allocated > payload/2 {
		t.Fatalf("blob allocated %d bytes on disk, want sparse (< %d)", allocated, payload/2)
	}
}
