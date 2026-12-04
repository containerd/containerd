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
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"sync"
)

// LogFile serializes CRI records and retains the active file while a checkpoint
// reads its history, even if kubelet rotates the pathname and reopens logging.
type LogFile struct {
	mu        sync.Mutex
	file      *os.File
	closed    bool
	snapshots int
	writeErr  error
}

// NewLogFile takes ownership of a log file opened for appending. Snapshots also
// require read access to that descriptor.
func NewLogFile(f *os.File) *LogFile {
	return &LogFile{file: f}
}

// Write serializes complete formatted records from stdout and stderr.
func (f *LogFile) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return 0, os.ErrClosed
	}
	n, err := f.file.Write(p)
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	if err != nil && f.writeErr == nil {
		f.writeErr = err
	}
	return n, err
}

// Close releases the logger's ownership of the file. Snapshots retain it until
// their readers have closed.
func (f *LogFile) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return os.ErrClosed
	}
	f.closed = true
	if f.snapshots == 0 {
		return f.file.Close()
	}
	return nil
}

func (f *LogFile) snapshot(ctx context.Context) (io.ReadCloser, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	if f.closed {
		return nil, 0, os.ErrClosed
	}
	if f.writeErr != nil {
		return nil, 0, fmt.Errorf("log file has failed writes: %w", f.writeErr)
	}
	info, err := f.file.Stat()
	if err != nil {
		return nil, 0, err
	}
	if !info.Mode().IsRegular() {
		return nil, 0, fmt.Errorf("log file %q is not regular", f.file.Name())
	}
	size, err := completeLogSize(ctx, f.file, info.Size())
	if err != nil {
		return nil, 0, err
	}
	f.snapshots++
	return &logSnapshot{SectionReader: io.NewSectionReader(f.file, 0, size), file: f}, size, nil
}

// A short write or a previous daemon crash can leave an incomplete physical CRI
// record at the end of the file. Only the preceding complete records are saved.
func completeLogSize(ctx context.Context, f *os.File, size int64) (int64, error) {
	var buf [defaultBufSize]byte
	for size > 0 {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		start := max(int64(0), size-int64(len(buf)))
		b := buf[:size-start]
		if _, err := f.ReadAt(b, start); err != nil {
			return 0, fmt.Errorf("read log file %q: %w", f.Name(), err)
		}
		if i := bytes.LastIndexByte(b, '\n'); i >= 0 {
			return start + int64(i) + 1, nil
		}
		size = start
	}
	return 0, nil
}

type logSnapshot struct {
	*io.SectionReader
	file *LogFile
	once sync.Once
	err  error
}

func (s *logSnapshot) Close() error {
	s.once.Do(func() {
		s.file.mu.Lock()
		defer s.file.mu.Unlock()
		s.file.snapshots--
		if s.file.closed && s.file.snapshots == 0 {
			s.err = s.file.file.Close()
		}
	})
	return s.err
}
