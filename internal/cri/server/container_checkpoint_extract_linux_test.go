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

package server

import (
	"archive/tar"
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

// buildTestCheckpointTar writes a PAX tar that mimics a VM checkpoint payload:
// a few KB of metadata alongside multi-MB "block image" members large enough
// that the extractor must skip their bodies without reading them.
func buildTestCheckpointTar(t *testing.T, bigSize int) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	files := []struct {
		name string
		data []byte
	}{
		{"config.dump", []byte(`{"id":"guest-1"}`)},
		{"memory", bytes.Repeat([]byte{0xAB}, bigSize)},
		{"rootfs-diff.drive_0", bytes.Repeat([]byte{0xCD}, bigSize)},
		{"spec.dump", []byte(`{"ociVersion":"1.0.2"}`)},
		{"state", []byte("firecracker-state")},
		{"status.dump", []byte(`{"metadata":{"name":"wl"}}`)},
	}
	for _, f := range files {
		require.NoError(t, tw.WriteHeader(&tar.Header{
			Name:     f.name,
			Mode:     0o600,
			Size:     int64(len(f.data)),
			Typeflag: tar.TypeReg,
		}))
		_, err := tw.Write(f.data)
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	return buf.Bytes()
}

func TestExtractTarMembersRandomSkipsLargeBodies(t *testing.T) {
	// 1 MiB "block images" exceed the tiny maxSize below, so they must be
	// skipped by offset and never materialised.
	big := 1 << 20
	tarBytes := buildTestCheckpointTar(t, big)

	dir := t.TempDir()
	written, err := extractTarMembersRandom(bytes.NewReader(tarBytes), int64(len(tarBytes)), dir, 4096)
	require.NoError(t, err)

	// Only the small members are written.
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	names := map[string]bool{}
	for _, e := range entries {
		names[e.Name()] = true
	}
	for _, want := range []string{"config.dump", "spec.dump", "state", "status.dump"} {
		require.Truef(t, names[want], "expected small member %q extracted", want)
	}
	require.False(t, names["memory"], "large member must be skipped")
	require.False(t, names["rootfs-diff.drive_0"], "large member must be skipped")

	// Content integrity of an extracted member.
	got, err := os.ReadFile(filepath.Join(dir, "config.dump"))
	require.NoError(t, err)
	require.Equal(t, `{"id":"guest-1"}`, string(got))

	// Written bytes should equal the sum of the small member sizes, far below
	// the multi-MiB archive.
	require.Less(t, written, int64(4096))
}

func TestExtractTarMembersRandomFullExtractWhenBoundLarge(t *testing.T) {
	big := 64 << 10
	tarBytes := buildTestCheckpointTar(t, big)
	dir := t.TempDir()
	// maxSize above the biggest member extracts everything.
	_, err := extractTarMembersRandom(bytes.NewReader(tarBytes), int64(len(tarBytes)), dir, 1<<30)
	require.NoError(t, err)
	for _, want := range []string{"config.dump", "memory", "rootfs-diff.drive_0", "spec.dump", "state", "status.dump"} {
		_, statErr := os.Stat(filepath.Join(dir, want))
		require.NoErrorf(t, statErr, "expected member %q", want)
	}
}

// countingReaderAt records how many bytes are actually read, so we can prove
// skipped members are not streamed.
type countingReaderAt struct {
	r    *bytes.Reader
	read int64
}

func (c *countingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	n, err := c.r.ReadAt(p, off)
	c.read += int64(n)
	return n, err
}

func TestExtractTarMembersRandomDoesNotReadSkippedBody(t *testing.T) {
	big := 4 << 20
	tarBytes := buildTestCheckpointTar(t, big)
	cra := &countingReaderAt{r: bytes.NewReader(tarBytes)}
	dir := t.TempDir()
	_, err := extractTarMembersRandom(cra, int64(len(tarBytes)), dir, 4096)
	require.NoError(t, err)
	// Total archive is > 8 MiB (two 4 MiB members). If the bodies were
	// streamed, read would be ~ the whole archive; skipping by offset keeps it
	// to headers plus the tiny members.
	require.Lessf(t, cra.read, int64(64<<10), "extractor read %d bytes; skipped bodies must not be streamed", cra.read)
}

// TestExtractTarMembersRandomPaxSizeOverridesHeader reproduces the real
// checkpoint encoding: a member whose header size field is 0 and whose true
// size (10 GiB, above the inline bound) comes from a preceding PAX "size"
// record. The extractor must skip it by the PAX size rather than trusting the
// zero header size (which would misplace the next header and read garbage).
func TestExtractTarMembersRandomPaxSizeOverridesHeader(t *testing.T) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	// Force a PAX size record by exceeding the ustar fixed-size limit only
	// conceptually: archive/tar emits a PAX "size" record for values that do
	// not fit, but it still writes a valid octal header here. To emulate the
	// real "header=0, pax=size" shape we hand-assemble the tar below instead.

	// Small metadata members written by the normal writer.
	for _, f := range []struct {
		name string
		data []byte
	}{
		{"config.dump", []byte(`{"id":"g"}`)},
		{"spec.dump", []byte(`{"ociVersion":"1.0.2"}`)},
		{"status.dump", []byte(`{"metadata":{"name":"wl"}}`)},
	} {
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o600, Size: int64(len(f.data)), Typeflag: tar.TypeReg}))
		_, err := tw.Write(f.data)
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())

	// Build a hand-crafted PAX region: an x header declaring size=8MiB, then a
	// real member header whose own octal size field is 0 (exactly like the real
	// checkpoint), then an 8 MiB hole for the body, then a trailing small
	// member. The extractor must trust the PAX size to seek past the body.
	const bigSize = int64(8) << 20
	var tail bytes.Buffer
	paxBody := []byte(paxRecord("size", "8388608")) // 8 MiB, matches bigSize
	require.NoError(t, writeRawHeader(&tail, "PaxHeaders.0/rootfs-diff.drive_0", int64(len(paxBody)), 'x'))
	tail.Write(paxBody)
	if pad := roundUp512(int64(len(paxBody))) - int64(len(paxBody)); pad > 0 {
		tail.Write(make([]byte, pad))
	}
	require.NoError(t, writeRawHeaderWithSizeField0(&tail, "rootfs-diff.drive_0", '0'))

	dir := t.TempDir()
	archivePath := filepath.Join(dir, "payload.tar")
	f, err := os.Create(archivePath)
	require.NoError(t, err)
	// Strip the 1024-byte end-of-archive marker tar.Writer appended so our
	// hand-built members follow the small metadata members directly.
	head := buf.Bytes()[:buf.Len()-1024]
	_, err = f.Write(head)
	require.NoError(t, err)
	_, err = f.Write(tail.Bytes())
	require.NoError(t, err)
	// Drive the body hole by seeking past it (sparse file, like the real blob).
	_, err = f.Seek(roundUp512(bigSize), io.SeekCurrent)
	require.NoError(t, err)
	var trailer bytes.Buffer
	require.NoError(t, writeRawHeader(&trailer, "after.dump", int64(len("tail-data")), '0'))
	trailer.WriteString("tail-data")
	_, err = f.Write(trailer.Bytes())
	require.NoError(t, err)
	require.NoError(t, f.Close())

	src, err := os.Open(archivePath)
	require.NoError(t, err)
	defer src.Close()
	st, err := src.Stat()
	require.NoError(t, err)

	out := t.TempDir()
	_, err = extractTarMembersRandom(src, st.Size(), out, 4096)
	require.NoError(t, err)
	// All small members extracted (before and after the skipped 10 GiB body).
	for _, want := range []string{"config.dump", "spec.dump", "status.dump", "after.dump"} {
		_, statErr := os.Stat(filepath.Join(out, want))
		require.NoErrorf(t, statErr, "expected %q", want)
	}
	require.NoFileExists(t, filepath.Join(out, "rootfs-diff.drive_0"))
	body, err := os.ReadFile(filepath.Join(out, "after.dump"))
	require.NoError(t, err)
	require.Equal(t, "tail-data", string(body))
}

func paxRecord(key, value string) string {
	// "<len> <key>=<value>\n" where len counts the whole record.
	payload := " " + key + "=" + value + "\n"
	// Iterate to a fixed point since the length digits affect the length.
	length := len(payload) + 1
	for {
		rec := strconv.Itoa(length) + payload
		if len(rec) == length {
			return rec
		}
		length = len(rec)
	}
}

func writeRawHeader(w *bytes.Buffer, name string, size int64, typeflag byte) error {
	h := make([]byte, 512)
	copy(h[0:100], name)
	copy(h[100:108], []byte("0000600\x00"))
	copy(h[108:116], []byte("0000000\x00"))
	copy(h[116:124], []byte("0000000\x00"))
	copy(h[124:136], []byte(fmt.Sprintf("%011o\x00", size)))
	copy(h[136:148], []byte("00000000000\x00"))
	h[156] = typeflag
	copy(h[257:263], "ustar\x00")
	copy(h[263:265], "00")
	// Checksum: spaces during computation.
	for i := 148; i < 156; i++ {
		h[i] = ' '
	}
	var sum int
	for _, b := range h {
		sum += int(b)
	}
	copy(h[148:156], []byte(fmt.Sprintf("%06o\x00 ", sum)))
	_, err := w.Write(h)
	return err
}

func writeRawHeaderWithSizeField0(w *bytes.Buffer, name string, typeflag byte) error {
	return writeRawHeader(w, name, 0, typeflag)
}

func TestParseTarNumberBase256(t *testing.T) {
	// GNU base-256 encoding of 10737418240 (10 GiB).
	var field [12]byte
	field[0] = 0x80
	v := int64(10737418240)
	for i := 11; i >= 1; i-- {
		field[i] = byte(v)
		v >>= 8
	}
	got, err := parseTarNumber(field[:])
	require.NoError(t, err)
	require.Equal(t, int64(10737418240), got)
}

func TestParsePaxRecords(t *testing.T) {
	// Use the real record encoder so the length prefixes are correct.
	body := paxRecord("path", "rootfs-diff.drive_0") + paxRecord("size", "10737418240")
	recs := parsePaxRecords([]byte(body))
	require.Equal(t, "rootfs-diff.drive_0", recs["path"])
	require.Equal(t, "10737418240", recs["size"])
}
