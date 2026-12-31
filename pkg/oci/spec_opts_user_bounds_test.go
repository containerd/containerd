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

package oci

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"testing/fstest"
	"time"

	"github.com/moby/sys/user"
	"github.com/opencontainers/runtime-spec/specs-go"
	"github.com/stretchr/testify/assert"

	"github.com/containerd/containerd/v2/core/containers"
)

// TestUserIDBoundsFromFS asserts that a UID/GID read from an image's
// /etc/passwd or /etc/group is rejected when it falls outside the range
// OCI accepts ([0, MaxUint32-1]), instead of wrapping when narrowed to the
// spec's uint32 fields (for example 1<<32 -> 0, i.e. root).
func TestUserIDBoundsFromFS(t *testing.T) {
	t.Parallel()

	// MaxUint32 is the first value past the bound; 1<<32 additionally wraps
	// to 0 (root) when cast to uint32.
	overflows := []string{"4294967295", "4294967296"}

	t.Run("passwd uid past bound is rejected", func(t *testing.T) {
		t.Parallel()
		for _, overflow := range overflows {
			fsys := fstest.MapFS{
				"etc/passwd": &fstest.MapFile{Data: []byte("evil:x:" + overflow + ":10::/:/bin/sh\n"), Mode: 0o644},
			}
			_, err := UserFromFS(fsys, func(u user.User) bool { return u.Name == "evil" })
			assert.ErrorContains(t, err, "out of range", "uid %s", overflow)
		}
	})

	t.Run("passwd gid past bound is rejected", func(t *testing.T) {
		t.Parallel()
		for _, overflow := range overflows {
			fsys := fstest.MapFS{
				"etc/passwd": &fstest.MapFile{Data: []byte("evil:x:10:" + overflow + "::/:/bin/sh\n"), Mode: 0o644},
			}
			_, err := UserFromFS(fsys, func(u user.User) bool { return u.Name == "evil" })
			assert.ErrorContains(t, err, "out of range", "gid %s", overflow)
		}
	})

	t.Run("group gid past bound is rejected", func(t *testing.T) {
		t.Parallel()
		for _, overflow := range overflows {
			fsys := fstest.MapFS{
				"etc/group": &fstest.MapFile{Data: []byte("evil:x:" + overflow + ":\n"), Mode: 0o644},
			}
			_, err := GIDFromFS(fsys, func(g user.Group) bool { return g.Name == "evil" })
			assert.ErrorContains(t, err, "out of range", "gid %s", overflow)

			_, err = getSupplementalGroupsFromFS(fsys, func(g user.Group) bool { return g.Name == "evil" })
			assert.ErrorContains(t, err, "out of range", "gid %s", overflow)
		}
	})

	t.Run("in-range ids are accepted", func(t *testing.T) {
		t.Parallel()

		// user.User and user.Group keep ids in an int, so the largest id OCI
		// accepts is not representable on a 32-bit platform and is refused
		// there; see TestUserIDTooWideForPlatform.
		if strconv.IntSize == 32 {
			t.Skip("ids above MaxInt32 do not fit in user.User.Uid on 32-bit platforms")
		}

		const maxValid = "4294967294" // MaxUint32-1, the largest id OCI accepts
		fsys := fstest.MapFS{
			"etc/passwd": &fstest.MapFile{Data: []byte("app:x:" + maxValid + ":" + maxValid + "::/:/bin/sh\n"), Mode: 0o644},
			"etc/group":  &fstest.MapFile{Data: []byte("app:x:" + maxValid + ":\n"), Mode: 0o644},
		}
		usr, err := UserFromFS(fsys, func(u user.User) bool { return u.Name == "app" })
		assert.NoError(t, err)
		assert.Equal(t, int64(4294967294), int64(usr.Uid))

		gid, err := GIDFromFS(fsys, func(g user.Group) bool { return g.Name == "app" })
		assert.NoError(t, err)
		assert.Equal(t, uint32(4294967294), gid)
	})
}

// TestOpenUserFileCapsReads asserts the boundary behavior of the read cap:
// well below, ending exactly at, and past maxUserFileBytes.
//
// Regression test for CVE-2026-47262 / GHSA-jpcc-p29g-p8mq
func TestOpenUserFileCapsReads(t *testing.T) {
	t.Parallel()

	beyond := []byte("\nbeyond:x:42:\n")

	for _, tc := range []struct {
		name     string
		padBytes int
		wantGids []uint32
		wantErr  bool
	}{
		{
			name:     "pad below cap, beyond is parsed",
			padBytes: 100,
			wantGids: []uint32{42},
		},
		{
			name:     "beyond ends exactly at cap, is parsed",
			padBytes: maxUserFileBytes - len(beyond),
			wantGids: []uint32{42},
		},
		{
			name:     "pad past cap, read errors out",
			padBytes: maxUserFileBytes,
			wantErr:  true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			pattern := []byte("# padding\n")
			pad := bytes.Repeat(pattern, (tc.padBytes+len(pattern)-1)/len(pattern))[:tc.padBytes]
			if len(pad) > 0 {
				pad[len(pad)-1] = '\n'
			}

			data := append(pad, beyond...)
			fsys := fstest.MapFS{
				"etc/group": &fstest.MapFile{Data: data, Mode: 0o644},
			}

			gids, err := getSupplementalGroupsFromFS(fsys, func(g user.Group) bool {
				return g.Name == "beyond"
			})
			if tc.wantErr {
				assert.ErrorContains(t, err, "exceeds")
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, tc.wantGids, gids)
		})
	}
}

// TestOpenUserFileRejectsNonRegularFiles verifies that non-regular files
// are refused before any byte is read from them.
func TestOpenUserFileRejectsNonRegularFiles(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		mode fs.FileMode
	}{
		{name: "char device", mode: fs.ModeDevice | fs.ModeCharDevice | 0o666},
		{name: "socket", mode: fs.ModeSocket | 0o666},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := &nonRegularFile{mode: tc.mode}
			rootFS := singleFileFS{name: "etc/group", file: f}

			_, err := getSupplementalGroupsFromFS(rootFS, nil)
			assert.Error(t, err)
			assert.False(t, f.readCalled, "Read should not be called on non-regular file")
		})
	}
}

// nonRegularFile implements fs.File and reports a configurable non-regular
// mode via Stat.
type nonRegularFile struct {
	mode       fs.FileMode
	readCalled bool
}

func (f *nonRegularFile) Read([]byte) (int, error) {
	f.readCalled = true
	return 0, errors.New("read should not be called on non-regular file")
}

func (f *nonRegularFile) Stat() (fs.FileInfo, error) {
	return nonRegularFileInfo{mode: f.mode}, nil
}
func (f *nonRegularFile) Close() error { return nil }

type nonRegularFileInfo struct {
	mode fs.FileMode
}

func (nonRegularFileInfo) Name() string        { return "group" }
func (nonRegularFileInfo) Size() int64         { return 0 }
func (i nonRegularFileInfo) Mode() fs.FileMode { return i.mode }
func (nonRegularFileInfo) ModTime() time.Time  { return time.Time{} }
func (nonRegularFileInfo) IsDir() bool         { return false }
func (nonRegularFileInfo) Sys() any            { return nil }

// singleFileFS routes a single name to a single fs.File and returns
// fs.ErrNotExist for everything else.
type singleFileFS struct {
	name string
	file fs.File
}

func (s singleFileFS) Open(name string) (fs.File, error) {
	if name == s.name {
		return s.file, nil
	}
	return nil, fs.ErrNotExist
}

// TestMalformedUserIDFromFS asserts that an entry whose uid or gid field is
// not a number is not treated as a usable entry. The parser in
// github.com/moby/sys/user discards the conversion error, so such a field
// arrives as 0, which a bound check cannot tell from a real id: a malformed
// entry would otherwise resolve to root.
func TestMalformedUserIDFromFS(t *testing.T) {
	t.Parallel()

	malformed := []string{"not-a-uid", "", "+", "-1", "-99999999999999999999", "0x10"}

	t.Run("passwd uid", func(t *testing.T) {
		t.Parallel()
		for _, id := range malformed {
			fsys := fstest.MapFS{
				"etc/passwd": &fstest.MapFile{Data: []byte("evil:x:" + id + ":10::/:/bin/sh\n"), Mode: 0o644},
			}
			usr, err := UserFromFS(fsys, func(u user.User) bool { return u.Name == "evil" })
			assert.Error(t, err, "uid %q resolved to uid %d", id, usr.Uid)
		}
	})

	t.Run("passwd gid", func(t *testing.T) {
		t.Parallel()
		for _, id := range malformed {
			fsys := fstest.MapFS{
				"etc/passwd": &fstest.MapFile{Data: []byte("evil:x:10:" + id + "::/:/bin/sh\n"), Mode: 0o644},
			}
			usr, err := UserFromFS(fsys, func(u user.User) bool { return u.Name == "evil" })
			assert.Error(t, err, "gid %q resolved to gid %d", id, usr.Gid)
		}
	})

	t.Run("group gid", func(t *testing.T) {
		t.Parallel()
		for _, id := range malformed {
			fsys := fstest.MapFS{
				"etc/group": &fstest.MapFile{Data: []byte("evilgrp:x:" + id + ":\n"), Mode: 0o644},
			}
			gid, err := GIDFromFS(fsys, func(g user.Group) bool { return g.Name == "evilgrp" })
			assert.Error(t, err, "gid %q resolved to gid %d", id, gid)

			gids, err := getSupplementalGroupsFromFS(fsys, func(g user.Group) bool { return g.Name == "evilgrp" })
			assert.NoError(t, err)
			assert.Empty(t, gids, "gid %q resolved to %v", id, gids)
		}
	})

	// A line the parser cannot read an id from parses as id 0, so skipping it
	// also keeps it from matching a lookup for root ahead of the real entry.
	t.Run("does not shadow a well-formed entry", func(t *testing.T) {
		t.Parallel()

		fsys := fstest.MapFS{
			"etc/passwd": &fstest.MapFile{Data: []byte("# comment\nroot:x:0:0:root:/root:/bin/sh\n"), Mode: 0o644},
			"etc/group":  &fstest.MapFile{Data: []byte("broken:x::\nroot:x:0:\n"), Mode: 0o644},
		}

		usr, err := UserFromFS(fsys, func(u user.User) bool { return u.Uid == 0 })
		assert.NoError(t, err)
		assert.Equal(t, "root", usr.Name)

		gids, err := getSupplementalGroupsFromFS(fsys, func(g user.Group) bool { return g.Gid == 0 })
		assert.NoError(t, err)
		assert.Equal(t, []uint32{0}, gids)
	})
}

// TestSignedUserIDFromFS asserts that an id with a leading plus sign is read
// the way the parser in github.com/moby/sys/user reads it. Skipping the entry
// instead would leave the user looking absent, and WithUser's missing-user
// fallback would then run the container with gid 0 rather than its own gid.
func TestSignedUserIDFromFS(t *testing.T) {
	t.Parallel()

	passwd := "root:x:0:0:root:/root:/bin/sh\napp:x:+1000:+10::/:/bin/sh\n"
	group := "root:x:0:\napp:x:+10:app\n"

	fsys := fstest.MapFS{
		"etc/passwd": &fstest.MapFile{Data: []byte(passwd), Mode: 0o644},
		"etc/group":  &fstest.MapFile{Data: []byte(group), Mode: 0o644},
	}

	usr, err := UserFromFS(fsys, func(u user.User) bool { return u.Uid == 1000 })
	assert.NoError(t, err)
	assert.Equal(t, user.User{Name: "app", Pass: "x", Uid: 1000, Gid: 10, Home: "/", Shell: "/bin/sh"}, usr)

	gid, err := GIDFromFS(fsys, func(g user.Group) bool { return g.Name == "app" })
	assert.NoError(t, err)
	assert.Equal(t, uint32(10), gid)

	gids, err := getSupplementalGroupsFromFS(fsys, func(g user.Group) bool { return g.Gid == 10 })
	assert.NoError(t, err)
	assert.Equal(t, []uint32{10}, gids)

	td := t.TempDir()
	if err := os.MkdirAll(filepath.Join(td, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(td, "etc", "passwd"), []byte(passwd), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(td, "etc", "group"), []byte(group), 0o644); err != nil {
		t.Fatal(err)
	}
	c := containers.Container{ID: t.Name()}
	s := Spec{
		Version: specs.Version,
		Root:    &specs.Root{Path: td},
		Linux:   &specs.Linux{},
	}
	err = WithUser("1000")(context.Background(), nil, &c, &s)
	assert.NoError(t, err)
	assert.Equal(t, specs.User{UID: 1000, GID: 10, AdditionalGids: []uint32{10}}, s.Process.User)
}

// TestUserIDTooWideForPlatform asserts that an id OCI accepts but the int in
// user.User and user.Group cannot hold is never narrowed before an entry is
// matched. Narrowing it would hide the entry from a lookup for that id, and
// let the entry match a lookup for MaxInt32 instead.
func TestUserIDTooWideForPlatform(t *testing.T) {
	t.Parallel()

	// MaxUint32-1, the largest id OCI accepts, which does not fit in an int
	// on a 32-bit platform.
	const wide = 4294967294

	fsys := fstest.MapFS{
		"etc/passwd": &fstest.MapFile{Data: []byte("big:x:4294967294:4294967294::/:/bin/sh\n"), Mode: 0o644},
		"etc/group":  &fstest.MapFile{Data: []byte("big:x:4294967294:\n"), Mode: 0o644},
	}

	t.Run("a lookup for the id finds the entry or is refused", func(t *testing.T) {
		t.Parallel()

		usr, err := UserFromFS(fsys, func(u user.User) bool { return int64(u.Uid) == wide })
		if strconv.IntSize == 32 {
			assert.ErrorIs(t, err, errIDTooWide)
		} else {
			assert.NoError(t, err)
			assert.Equal(t, "big", usr.Name)
		}

		gid, err := GIDFromFS(fsys, func(g user.Group) bool { return int64(g.Gid) == wide })
		if strconv.IntSize == 32 {
			assert.ErrorIs(t, err, errIDTooWide)
		} else {
			assert.NoError(t, err)
			assert.Equal(t, uint32(wide), gid)
		}
	})

	t.Run("a lookup for another id does not find the entry", func(t *testing.T) {
		t.Parallel()

		usr, err := UserFromFS(fsys, func(u user.User) bool { return u.Uid == math.MaxInt32 })
		if strconv.IntSize == 32 {
			assert.ErrorIs(t, err, errIDTooWide)
		} else {
			assert.ErrorIs(t, err, ErrNoUsersFound)
		}
		assert.NotEqual(t, "big", usr.Name)

		_, err = GIDFromFS(fsys, func(g user.Group) bool { return g.Gid == math.MaxInt32 })
		if strconv.IntSize == 32 {
			assert.ErrorIs(t, err, errIDTooWide)
		} else {
			assert.ErrorIs(t, err, ErrNoGroupsFound)
		}
	})
}

// TestWithUserUnreadableGIDFromFS asserts that a passwd entry matching the
// requested user whose gid field cannot be read is reported. Skipping such an
// entry would leave the user looking absent, and WithUser's missing-user
// fallback would then run the container with gid 0.
func TestWithUserUnreadableGIDFromFS(t *testing.T) {
	t.Parallel()

	td := t.TempDir()
	if err := os.MkdirAll(filepath.Join(td, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	passwd := "root:x:0:0:root:/root:/bin/sh\napp:x:1000:-1::/:/bin/sh\n"
	if err := os.WriteFile(filepath.Join(td, "etc", "passwd"), []byte(passwd), 0o644); err != nil {
		t.Fatal(err)
	}

	c := containers.Container{ID: t.Name()}
	for _, userstr := range []string{"1000", "app", "app:0"} {
		t.Run(userstr, func(t *testing.T) {
			t.Parallel()

			s := Spec{
				Version: specs.Version,
				Root:    &specs.Root{Path: td},
				Linux:   &specs.Linux{},
			}
			err := WithUser(userstr)(context.Background(), nil, &c, &s)
			assert.ErrorIs(t, err, errNotAnID)
		})
	}
}
