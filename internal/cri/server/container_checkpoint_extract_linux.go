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
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// maxInlineCheckpointMember is the largest member extractTarMembersRandom will
// materialise. VM checkpoints carry a few KB of metadata (spec/config/status
// dumps) alongside multi-GB block images (memory + rootfs diffs). The metadata
// is all that the CRI import path needs from the payload tar; the block images
// are consumed by the kata shim from the separately published artifact
// directory. Anything larger than this bound is skipped by offset arithmetic
// and never read.
const maxInlineCheckpointMember = 64 << 20 // 64 MiB

// errTarTruncated reports a tar stream shorter than its declared members.
var errTarTruncated = errors.New("checkpoint tar truncated")

// extractTarMembersRandom writes only the members of the tar stream in r whose
// declared size is <= maxSize into dir, and skips every larger member using
// random access (io.ReaderAt) offset arithmetic without reading its body.
//
// A VM checkpoint payload is a PAX tar whose members include a ~1.5 GiB memory
// image and two ~10 GiB rootfs diffs (sparse on disk). Streaming that through
// tar.Reader reads the full logical size — even a filter that "skips" the big
// members still has to consume their bytes to reach the next header. Seeking
// past them by size removes the multi-second read and the multi-GB write.
//
// Only regular files and directories are materialised; the checkpoint payload
// has no others. Names are reduced to their base element so a crafted header
// cannot escape dir.
func extractTarMembersRandom(r io.ReaderAt, archiveSize int64, dir string, maxSize int64) (int64, error) {
	var (
		off       int64
		written   int64
		pax       map[string]string
		gnuLong   string
		haveGNU   bool
		blockSize = int64(512)
		headerBlk [512]byte
	)
	for {
		if off+blockSize > archiveSize {
			// No explicit end-of-archive marker left; treat as done.
			return written, nil
		}
		if _, err := r.ReadAt(headerBlk[:], off); err != nil {
			return written, fmt.Errorf("read tar header at %d: %w", off, err)
		}
		if isZeroBlock(headerBlk[:]) {
			return written, nil
		}

		typeflag := headerBlk[156]
		headerSize, err := parseTarNumber(headerBlk[124:136])
		if err != nil {
			return written, fmt.Errorf("parse tar size at %d: %w", off, err)
		}
		if headerSize < 0 {
			return written, fmt.Errorf("negative tar member size at %d", off)
		}
		name := cString(headerBlk[0:100])
		if prefix := cString(headerBlk[345:500]); prefix != "" {
			name = prefix + "/" + name
		}
		dataOff := off + blockSize

		switch typeflag {
		case 'x', 'g':
			// PAX extended header: its body is a set of length-prefixed
			// records describing the *next* member.
			if dataOff+headerSize > archiveSize {
				return written, errTarTruncated
			}
			body := make([]byte, headerSize)
			if _, err := r.ReadAt(body, dataOff); err != nil {
				return written, fmt.Errorf("read pax header at %d: %w", dataOff, err)
			}
			if typeflag == 'x' {
				pax = parsePaxRecords(body)
			}
			off = dataOff + roundUp512(headerSize)
			continue
		case 'L':
			// GNU long name for the next member.
			if dataOff+headerSize > archiveSize {
				return written, errTarTruncated
			}
			body := make([]byte, headerSize)
			if _, err := r.ReadAt(body, dataOff); err != nil {
				return written, fmt.Errorf("read gnu longname at %d: %w", dataOff, err)
			}
			gnuLong = strings.TrimRight(string(body), "\x00")
			haveGNU = true
			off = dataOff + roundUp512(headerSize)
			continue
		}

		// Effective name/size may be overridden by the immediately preceding
		// PAX/GNU header for this member.
		effSize := headerSize
		if v, ok := pax["size"]; ok {
			n, perr := strconv.ParseInt(v, 10, 64)
			if perr != nil || n < 0 {
				return written, fmt.Errorf("invalid pax size %q: %w", v, perr)
			}
			effSize = n
		}
		if v, ok := pax["path"]; ok && v != "" {
			name = v
		}
		if haveGNU && gnuLong != "" {
			name = gnuLong
		}
		pax, gnuLong, haveGNU = nil, "", false

		if dataOff+effSize > archiveSize {
			return written, errTarTruncated
		}

		if effSize <= maxSize {
			// Safety: reduce to a single path element under dir.
			base := filepath.Base(filepath.Clean("/" + name))
			target := filepath.Join(dir, base)
			switch typeflag {
			case '5':
				if err := os.MkdirAll(target, 0o755); err != nil {
					return written, fmt.Errorf("create dir %s: %w", target, err)
				}
			case '0', 0, '7':
				n, werr := writeMemberFromAt(r, dataOff, effSize, target, tarFileMode(headerBlk[100:108]))
				if werr != nil {
					return written, werr
				}
				written += n
			default:
				// Other member types (symlink, char/block dev, fifo) do not
				// appear in a checkpoint payload; skip them.
			}
		}
		// Advance past the member body without reading it when skipped.
		off = dataOff + roundUp512(effSize)
	}
}

// writeMemberFromAt copies exactly size bytes starting at off from r into a
// freshly created file at path.
func writeMemberFromAt(r io.ReaderAt, off, size int64, path string, mode os.FileMode) (int64, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return 0, fmt.Errorf("create %s: %w", path, err)
	}
	section := io.NewSectionReader(r, off, size)
	n, err := io.Copy(f, section)
	closeErr := f.Close()
	if err != nil {
		return n, fmt.Errorf("write %s: %w", path, err)
	}
	if closeErr != nil {
		return n, fmt.Errorf("close %s: %w", path, closeErr)
	}
	return n, nil
}

// parsePaxRecords parses PAX extended header records of the form
// "<len> <key>=<value>\n".
func parsePaxRecords(buf []byte) map[string]string {
	records := make(map[string]string)
	for len(buf) > 0 {
		sp := indexByte(buf, ' ')
		if sp <= 0 {
			return records
		}
		recLen, err := strconv.Atoi(string(buf[:sp]))
		if err != nil || recLen <= sp || recLen > len(buf) {
			return records
		}
		rec := buf[sp+1 : recLen]
		// Drop trailing newline.
		rec = trimTrailingNewline(rec)
		if eq := indexByte(rec, '='); eq > 0 {
			records[string(rec[:eq])] = string(rec[eq+1:])
		}
		buf = buf[recLen:]
	}
	return records
}

// parseTarNumber decodes a tar numeric field: either NUL/space terminated octal
// ASCII or the GNU base-256 encoding when the high bit of the first byte is set.
func parseTarNumber(field []byte) (int64, error) {
	if len(field) == 0 {
		return 0, nil
	}
	if field[0]&0x80 != 0 {
		// base-256: big-endian, top bit is the indicator.
		var v int64
		v = int64(field[0] & 0x7f)
		for _, b := range field[1:] {
			v = v<<8 | int64(b)
		}
		return v, nil
	}
	s := strings.Trim(string(field), " \x00")
	if s == "" {
		return 0, nil
	}
	return strconv.ParseInt(s, 8, 64)
}

func isZeroBlock(b []byte) bool {
	for _, x := range b {
		if x != 0 {
			return false
		}
	}
	return true
}

func cString(b []byte) string {
	for i, x := range b {
		if x == 0 {
			return string(b[:i])
		}
	}
	return string(b)
}

func roundUp512(n int64) int64 {
	return (n + 511) &^ 511
}

func tarFileMode(b []byte) os.FileMode {
	n, err := parseTarNumber(b)
	if err != nil || n <= 0 {
		return 0o600
	}
	return os.FileMode(n)
}

func indexByte(b []byte, c byte) int {
	for i, x := range b {
		if x == c {
			return i
		}
	}
	return -1
}

func trimTrailingNewline(b []byte) []byte {
	if n := len(b); n > 0 && b[n-1] == '\n' {
		return b[:n-1]
	}
	return b
}
