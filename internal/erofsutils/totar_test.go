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

package erofsutils_test

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/containerd/continuity/tarconv"
	goerofs "github.com/erofs/go-erofs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/containerd/containerd/v2/internal/erofsutils"
)

type tarEntry struct {
	typeflag byte
	mode     int64
	uid, gid int
	size     int64
	linkname string
	devmajor int64
	devminor int64
	xattrs   map[string]string
	data     string
}

func xattr(name, value string) map[string]string {
	return map[string]string{"SCHILY.xattr." + name: value}
}

// TestWriteTar converts an OCI layer tar to an EROFS image, and checks that
// WriteTar turns the image back into an equivalent OCI layer tar.
func TestWriteTar(t *testing.T) {
	mtime := time.Unix(1700000000, 0)
	var src bytes.Buffer
	tw := tar.NewWriter(&src)
	add := func(hdr *tar.Header, data string) {
		hdr.ModTime = mtime
		hdr.Format = tar.FormatPAX
		hdr.Size = int64(len(data))
		require.NoError(t, tw.WriteHeader(hdr))
		_, err := io.WriteString(tw, data)
		require.NoError(t, err)
	}
	// An opaque marker of the root directory is kept, although the root
	// directory itself is not written.
	add(&tar.Header{Typeflag: tar.TypeDir, Name: "./", Mode: 0o755}, "")
	add(&tar.Header{Typeflag: tar.TypeReg, Name: ".wh..wh..opq", Mode: 0o600}, "")
	add(&tar.Header{Typeflag: tar.TypeDir, Name: "etc/", Mode: 0o755}, "")
	add(&tar.Header{Typeflag: tar.TypeReg, Name: "etc/hostname", Mode: 0o644, Uid: 1000, Gid: 1001,
		PAXRecords: xattr("user.foo", "bar")}, "hello\n")
	add(&tar.Header{Typeflag: tar.TypeLink, Name: "etc/hostname.link", Linkname: "etc/hostname"}, "")
	add(&tar.Header{Typeflag: tar.TypeSymlink, Name: "etc/localtime", Linkname: "/usr/share/zoneinfo/UTC", Mode: 0o777}, "")
	add(&tar.Header{Typeflag: tar.TypeLink, Name: "etc/localtime.link", Linkname: "etc/localtime"}, "")
	add(&tar.Header{Typeflag: tar.TypeReg, Name: "etc/.wh.removed", Mode: 0o600}, "")
	add(&tar.Header{Typeflag: tar.TypeDir, Name: "opaque/", Mode: 0o700}, "")
	add(&tar.Header{Typeflag: tar.TypeReg, Name: "opaque/.wh..wh..opq", Mode: 0o600}, "")
	add(&tar.Header{Typeflag: tar.TypeReg, Name: "opaque/file", Mode: 0o4755}, "x")
	// Zero-size regular files with the "overlay.whiteout" xattr are
	// whiteouts in directories whose "overlay.opaque" xattr is "x", and only
	// there.
	add(&tar.Header{Typeflag: tar.TypeDir, Name: "xwhiteout/", Mode: 0o755,
		PAXRecords: xattr("trusted.overlay.opaque", "x")}, "")
	add(&tar.Header{Typeflag: tar.TypeReg, Name: "xwhiteout/trusted", Mode: 0o644,
		PAXRecords: xattr("trusted.overlay.whiteout", "y")}, "")
	add(&tar.Header{Typeflag: tar.TypeDir, Name: "xwhiteout/user/", Mode: 0o755,
		PAXRecords: xattr("user.overlay.opaque", "x")}, "")
	add(&tar.Header{Typeflag: tar.TypeReg, Name: "xwhiteout/user/removed", Mode: 0o644,
		PAXRecords: xattr("user.overlay.whiteout", "y")}, "")
	add(&tar.Header{Typeflag: tar.TypeReg, Name: "etc/unmarked", Mode: 0o644,
		PAXRecords: xattr("trusted.overlay.whiteout", "y")}, "")
	add(&tar.Header{Typeflag: tar.TypeChar, Name: "null", Mode: 0o666, Devmajor: 1, Devminor: 3}, "")
	add(&tar.Header{Typeflag: tar.TypeBlock, Name: "blk", Mode: 0o660, Devmajor: 259, Devminor: 300}, "")
	add(&tar.Header{Typeflag: tar.TypeFifo, Name: "fifo", Mode: 0o644}, "")
	add(&tar.Header{Typeflag: tar.TypeLink, Name: "fifo.link", Linkname: "fifo"}, "")
	require.NoError(t, tw.Close())

	ctx := context.Background()
	layer := filepath.Join(t.TempDir(), "layer.erofs")
	require.NoError(t, erofsutils.ConvertTarErofs(ctx, &src, layer, ""))

	var out bytes.Buffer
	require.NoError(t, erofsutils.WriteTar(ctx, openEROFSImage(t, layer), &out))

	got := map[string]tarEntry{}
	tr := tar.NewReader(&out)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		data, err := io.ReadAll(tr)
		require.NoError(t, err)
		assert.Equal(t, mtime.Unix(), hdr.ModTime.Unix(), hdr.Name)
		var xattrs map[string]string
		for k, v := range hdr.PAXRecords {
			if name, ok := strings.CutPrefix(k, "SCHILY.xattr."); ok {
				if xattrs == nil {
					xattrs = map[string]string{}
				}
				xattrs[name] = v
			}
		}
		got[hdr.Name] = tarEntry{
			typeflag: hdr.Typeflag,
			mode:     hdr.Mode,
			uid:      hdr.Uid,
			gid:      hdr.Gid,
			size:     hdr.Size,
			linkname: hdr.Linkname,
			devmajor: hdr.Devmajor,
			devminor: hdr.Devminor,
			xattrs:   xattrs,
			data:     string(data),
		}
	}

	whiteout := tarEntry{typeflag: tar.TypeReg, mode: 0o600}
	assert.Equal(t, map[string]tarEntry{
		".wh..wh..opq": whiteout,
		"etc/":         {typeflag: tar.TypeDir, mode: 0o755},
		"etc/hostname": {typeflag: tar.TypeReg, mode: 0o644, uid: 1000, gid: 1001, size: 6,
			xattrs: map[string]string{"user.foo": "bar"}, data: "hello\n"},
		"etc/hostname.link": {typeflag: tar.TypeLink, mode: 0o644, uid: 1000, gid: 1001, linkname: "etc/hostname",
			xattrs: map[string]string{"user.foo": "bar"}},
		"etc/localtime":              {typeflag: tar.TypeSymlink, mode: 0o777, linkname: "/usr/share/zoneinfo/UTC"},
		"etc/localtime.link":         {typeflag: tar.TypeLink, mode: 0o777, linkname: "etc/localtime"},
		"etc/.wh.removed":            whiteout,
		"etc/unmarked":               {typeflag: tar.TypeReg, mode: 0o644},
		"opaque/":                    {typeflag: tar.TypeDir, mode: 0o700},
		"opaque/.wh..wh..opq":        whiteout,
		"opaque/file":                {typeflag: tar.TypeReg, mode: 0o4755, size: 1, data: "x"},
		"xwhiteout/":                 {typeflag: tar.TypeDir, mode: 0o755},
		"xwhiteout/.wh.trusted":      whiteout,
		"xwhiteout/user/":            {typeflag: tar.TypeDir, mode: 0o755},
		"xwhiteout/user/.wh.removed": whiteout,
		"null":                       {typeflag: tar.TypeChar, mode: 0o666, devmajor: 1, devminor: 3},
		"blk":                        {typeflag: tar.TypeBlock, mode: 0o660, devmajor: 259, devminor: 300},
		"fifo":                       {typeflag: tar.TypeFifo, mode: 0o644},
		"fifo.link":                  {typeflag: tar.TypeLink, mode: 0o644, linkname: "fifo"},
	}, got)
}

// TestWriteTarWhiteoutPrefix checks that WriteTar refuses a file whose name a
// tar layer would take for a whiteout: a regular file, or a whiteout itself,
// which would be written as another whiteout.
func TestWriteTarWhiteoutPrefix(t *testing.T) {
	for _, hdr := range []*tar.Header{
		{Typeflag: tar.TypeReg, Name: ".wh.file", Mode: 0o644},
		{Typeflag: tar.TypeChar, Name: ".wh..opq", Mode: 0o600},
	} {
		t.Run(hdr.Name, func(t *testing.T) {
			var src bytes.Buffer
			tw := tar.NewWriter(&src)
			require.NoError(t, tw.WriteHeader(hdr))
			require.NoError(t, tw.Close())

			layer := filepath.Join(t.TempDir(), "layer.erofs")
			f, err := os.Create(layer)
			require.NoError(t, err)
			w := goerofs.Create(f)
			require.NoError(t, tarconv.Apply(w, &src, tarconv.WithPreserveWhiteouts()))
			require.NoError(t, w.Close())
			require.NoError(t, f.Close())

			err = erofsutils.WriteTar(context.Background(), openEROFSImage(t, layer), io.Discard)
			assert.ErrorContains(t, err, "whiteout prefix")
		})
	}
}
