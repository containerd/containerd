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

package io

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	cioutil "github.com/containerd/containerd/v2/pkg/ioutil"
)

func newTestLogFile(t *testing.T, path string) *LogFile {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0600)
	require.NoError(t, err)
	return NewLogFile(f)
}

func TestLogSnapshotRetainsPrefixAcrossRotation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("os.OpenFile test fixture does not request FILE_SHARE_DELETE required for Windows log rotation")
	}
	path := filepath.Join(t.TempDir(), "0.log")
	f := newTestLogFile(t, path)
	const records = "2026-11-05T10:00:00Z stdout F 1\n2026-11-05T10:00:01Z stderr P partial\n"
	_, err := f.Write([]byte(records))
	require.NoError(t, err)

	snapshot, size, err := f.snapshot(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, snapshot.Close()) })
	require.EqualValues(t, len(records), size)

	require.NoError(t, os.Rename(path, path+".rotated"))
	replacement := newTestLogFile(t, path)
	t.Cleanup(func() { require.NoError(t, replacement.Close()) })
	_, err = replacement.Write([]byte("2026-11-05T10:00:02Z stdout F replacement\n"))
	require.NoError(t, err)
	_, err = f.Write([]byte("2026-11-05T10:00:03Z stdout F after checkpoint\n"))
	require.NoError(t, err)
	require.NoError(t, f.Close())

	got, err := io.ReadAll(snapshot)
	require.NoError(t, err)
	require.Equal(t, records, string(got))
	require.NoError(t, snapshot.Close())
	_, err = f.file.Stat()
	require.ErrorIs(t, err, os.ErrClosed)
}

func TestLogSnapshotContainsOnlyCompleteRecords(t *testing.T) {
	for _, tail := range []string{"", "unfinished", strings.Repeat("x", defaultBufSize*2)} {
		t.Run(fmt.Sprintf("tail_length_%d", len(tail)), func(t *testing.T) {
			f := newTestLogFile(t, filepath.Join(t.TempDir(), "0.log"))
			t.Cleanup(func() { require.NoError(t, f.Close()) })
			const record = "2026-11-05T10:00:00Z stdout P complete partial record\n"
			_, err := f.Write([]byte(record + tail))
			require.NoError(t, err)
			snapshot, size, err := f.snapshot(t.Context())
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, snapshot.Close()) })
			got, err := io.ReadAll(snapshot)
			require.NoError(t, err)
			require.EqualValues(t, len(record), size)
			require.Equal(t, record, string(got))
		})
	}

	t.Run("empty file", func(t *testing.T) {
		f := newTestLogFile(t, filepath.Join(t.TempDir(), "0.log"))
		t.Cleanup(func() { require.NoError(t, f.Close()) })
		snapshot, size, err := f.snapshot(t.Context())
		require.NoError(t, err)
		defer snapshot.Close()
		require.Zero(t, size)
		got, err := io.ReadAll(snapshot)
		require.NoError(t, err)
		require.Empty(t, got)
	})
}

func TestLogSnapshotsRetainFileUntilLastClose(t *testing.T) {
	f := newTestLogFile(t, filepath.Join(t.TempDir(), "0.log"))
	first, _, err := f.snapshot(t.Context())
	require.NoError(t, err)
	second, _, err := f.snapshot(t.Context())
	require.NoError(t, err)
	require.NoError(t, f.Close())
	_, _, err = f.snapshot(t.Context())
	require.ErrorIs(t, err, os.ErrClosed)
	_, err = f.Write([]byte("closed\n"))
	require.ErrorIs(t, err, os.ErrClosed)
	require.NoError(t, first.Close())
	require.NoError(t, first.Close())
	_, err = f.file.Stat()
	require.NoError(t, err)
	require.NoError(t, second.Close())
	_, err = f.file.Stat()
	require.ErrorIs(t, err, os.ErrClosed)
}

func TestLogSnapshotRejectsFailedWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "0.log")
	require.NoError(t, os.WriteFile(path, []byte("2026-11-05T10:00:00Z stdout F existing\n"), 0600))
	file, err := os.Open(path)
	require.NoError(t, err)
	f := NewLogFile(file)
	t.Cleanup(func() { require.NoError(t, f.Close()) })
	_, writeErr := f.Write([]byte("2026-11-05T10:00:01Z stdout F lost\n"))
	require.Error(t, writeErr)
	snapshot, _, err := f.snapshot(t.Context())
	require.Nil(t, snapshot)
	require.ErrorIs(t, err, writeErr)
}

func TestLogSnapshotCancellation(t *testing.T) {
	f := newTestLogFile(t, filepath.Join(t.TempDir(), "0.log"))
	t.Cleanup(func() { require.NoError(t, f.Close()) })
	_, err := f.Write([]byte(strings.Repeat("x", defaultBufSize*3)))
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	snapshot, _, err := f.snapshot(ctx)
	require.Nil(t, snapshot)
	require.ErrorIs(t, err, context.Canceled)
	_, err = completeLogSize(ctx, f.file, defaultBufSize*3)
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, f.snapshots)
}

func TestLogSnapshotConcurrentRecords(t *testing.T) {
	f := newTestLogFile(t, filepath.Join(t.TempDir(), "0.log"))
	t.Cleanup(func() { require.NoError(t, f.Close()) })
	const record = "2026-11-05T10:00:00Z stdout F record\n"
	var writers sync.WaitGroup
	for range 2 {
		writers.Go(func() {
			for range 100 {
				_, err := f.Write([]byte(record))
				if err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	for range 100 {
		snapshot, size, err := f.snapshot(t.Context())
		require.NoError(t, err)
		got, err := io.ReadAll(snapshot)
		require.NoError(t, err)
		require.NoError(t, snapshot.Close())
		require.EqualValues(t, len(got), size)
		require.Zero(t, len(got)%len(record))
		require.Equal(t, strings.Repeat(record, len(got)/len(record)), string(got))
	}
	writers.Wait()
}

func TestContainerIOSnapshotFollowsReopenedLogger(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("os.OpenFile test fixture does not request FILE_SHARE_DELETE required for Windows log rotation")
	}
	path := filepath.Join(t.TempDir(), "0.log")
	first := newTestLogFile(t, path)
	_, err := first.Write([]byte("2026-11-05T10:00:00Z stdout F first\n"))
	require.NoError(t, err)
	stdout, stopped := NewCRILogger(path, first, Stdout, 0)
	c := &ContainerIO{id: "container", stdoutGroup: cioutil.NewWriterGroup(), stderrGroup: cioutil.NewWriterGroup()}
	c.AddOutput("log", stdout, nil)
	before, _, err := c.SnapshotLog(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, before.Close()) })

	require.NoError(t, os.Rename(path, path+".rotated"))
	second := newTestLogFile(t, path)
	const record = "2026-11-05T10:00:01Z stdout F second\n"
	_, err = second.Write([]byte(record))
	require.NoError(t, err)
	stdout, newStopped := NewCRILogger(path, second, Stdout, 0)
	old, _ := c.AddOutput("log", stdout, nil)
	require.NoError(t, old.Close())
	<-stopped
	require.NoError(t, first.Close())
	defer func() {
		require.NoError(t, stdout.Close())
		<-newStopped
		require.NoError(t, second.Close())
	}()

	after, size, err := c.SnapshotLog(t.Context())
	require.NoError(t, err)
	defer after.Close()
	require.EqualValues(t, len(record), size)
	got, err := io.ReadAll(after)
	require.NoError(t, err)
	require.Equal(t, record, string(got))
	got, err = io.ReadAll(before)
	require.NoError(t, err)
	require.Contains(t, string(got), "first\n")
}
