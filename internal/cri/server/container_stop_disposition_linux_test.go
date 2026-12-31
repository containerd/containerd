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
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const sigTermBit = uint64(1) << 14

func statusContent(nspid string, blocked, ignored, caught uint64) string {
	s := "Name:\tinit\n"
	if nspid != "" {
		s += "NSpid:\t" + nspid + "\n"
	}
	return s + fmt.Sprintf("SigBlk:\t%016x\nSigIgn:\t%016x\nSigCgt:\t%016x\n", blocked, ignored, caught)
}

func TestParseProcSignalMasks(t *testing.T) {
	m, err := parseProcSignalMasks([]byte(statusContent("4242\t1", 0x10000, 0x1000, 0x4002)))
	require.NoError(t, err)
	assert.Equal(t, procSignalMasks{blocked: 0x10000, ignored: 0x1000, caught: 0x4002, nsInit: true}, m)

	for _, test := range []struct {
		desc       string
		nspid      string
		expectInit bool
	}{
		{desc: "process in the initial namespace", nspid: "4242"},
		{desc: "init of a nested namespace", nspid: "4242\t1", expectInit: true},
		{desc: "init of a doubly nested namespace", nspid: "4242\t77\t1", expectInit: true},
		{desc: "not the init of a nested namespace", nspid: "4242\t7"},
		{desc: "no NSpid line"},
	} {
		t.Run(test.desc, func(t *testing.T) {
			m, err := parseProcSignalMasks([]byte(statusContent(test.nspid, 0, 0, 0)))
			require.NoError(t, err)
			assert.Equal(t, test.expectInit, m.nsInit)
		})
	}

	for _, test := range []struct{ desc, status string }{
		{desc: "missing SigCgt", status: "SigBlk:\t0\nSigIgn:\t0\n"},
		{desc: "invalid hex", status: "SigBlk:\tzz\nSigIgn:\t0\nSigCgt:\t0\n"},
		{desc: "empty status"},
	} {
		t.Run(test.desc, func(t *testing.T) {
			_, err := parseProcSignalMasks([]byte(test.status))
			assert.Error(t, err)
		})
	}
}

func TestSignalBit(t *testing.T) {
	bit, ok := signalBit(syscall.SIGTERM)
	assert.True(t, ok)
	assert.Equal(t, sigTermBit, bit)

	bit, ok = signalBit(syscall.SIGKILL)
	assert.True(t, ok)
	assert.Equal(t, uint64(1)<<8, bit)

	_, ok = signalBit(0)
	assert.False(t, ok)
	_, ok = signalBit(65)
	assert.False(t, ok)
}

func TestReadProcSignalMasksAt(t *testing.T) {
	const pid = 100
	for _, test := range []struct {
		desc          string
		files         map[string]string // relative to the process directory
		dirs          []string
		expectErr     bool
		expectBlocked uint64
	}{
		{
			desc: "blocked by the only thread",
			files: map[string]string{
				"status":          statusContent("100\t1", sigTermBit, 0, 0),
				"task/100/status": statusContent("100\t1", sigTermBit, 0, 0),
			},
			expectBlocked: sigTermBit,
		},
		{
			desc: "unblocked by another thread",
			files: map[string]string{
				"status":          statusContent("100\t1", sigTermBit, 0, 0),
				"task/100/status": statusContent("100\t1", sigTermBit, 0, 0),
				"task/101/status": statusContent("101\t2", 0, 0, 0),
			},
		},
		{
			desc: "blocked by every thread",
			files: map[string]string{
				"status":          statusContent("100\t1", sigTermBit, 0, 0),
				"task/100/status": statusContent("100\t1", sigTermBit, 0, 0),
				"task/101/status": statusContent("101\t2", sigTermBit|1, 0, 0),
			},
			expectBlocked: sigTermBit,
		},
		{
			desc: "thread that exited is skipped",
			files: map[string]string{
				"status":          statusContent("100\t1", sigTermBit, 0, 0),
				"task/100/status": statusContent("100\t1", sigTermBit, 0, 0),
			},
			dirs:          []string{"task/101"},
			expectBlocked: sigTermBit,
		},
		{
			desc:  "nothing blocked needs no thread status",
			files: map[string]string{"status": statusContent("100\t1", 0, 0, 0)},
		},
		{
			desc:      "process is gone",
			expectErr: true,
		},
	} {
		t.Run(test.desc, func(t *testing.T) {
			procRoot := t.TempDir()
			dir := filepath.Join(procRoot, strconv.Itoa(pid))
			require.NoError(t, os.MkdirAll(dir, 0o755))
			for rel, content := range test.files {
				path := filepath.Join(dir, rel)
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
			}
			for _, rel := range test.dirs {
				require.NoError(t, os.MkdirAll(filepath.Join(dir, rel), 0o755))
			}

			m, err := readProcSignalMasksAt(procRoot, pid)
			if test.expectErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.expectBlocked, m.blocked)
			assert.True(t, m.nsInit)
		})
	}
}

type maskRead struct {
	masks procSignalMasks
	err   error
}

// fakeMaskReader returns the given reads in order, then repeats the last one.
func fakeMaskReader(reads []maskRead) (func() (procSignalMasks, error), *atomic.Int32) {
	var n atomic.Int32
	return func() (procSignalMasks, error) {
		i := min(int(n.Add(1))-1, len(reads)-1)
		return reads[i].masks, reads[i].err
	}, &n
}

func TestHoldStopSignal(t *testing.T) {
	init := procSignalMasks{nsInit: true}
	withCaught := procSignalMasks{nsInit: true, caught: sigTermBit}

	for _, test := range []struct {
		desc         string
		reads        []maskRead
		wait         time.Duration
		cancelAfter  time.Duration
		expectErr    error
		expectReads  int32
		readsAtLeast bool
	}{
		{
			desc:        "not a namespace init is not held back",
			reads:       []maskRead{{masks: procSignalMasks{}}},
			expectReads: 1,
		},
		{
			desc:        "init that catches the signal is not held back",
			reads:       []maskRead{{masks: withCaught}},
			expectReads: 1,
		},
		{
			desc:        "init that ignores the signal is not held back",
			reads:       []maskRead{{masks: procSignalMasks{nsInit: true, ignored: sigTermBit}}},
			expectReads: 1,
		},
		{
			desc:        "init that blocks the signal is not held back",
			reads:       []maskRead{{masks: procSignalMasks{nsInit: true, blocked: sigTermBit}}},
			expectReads: 1,
		},
		{
			desc:        "unrelated dispositions do not count",
			reads:       []maskRead{{masks: procSignalMasks{nsInit: true, caught: 1 << 1}}, {masks: withCaught}},
			expectReads: 2,
		},
		{
			desc:        "initial read fails",
			reads:       []maskRead{{err: errors.New("no such process")}},
			expectReads: 1,
		},
		{
			desc:        "handler installed while the signal is held back",
			reads:       []maskRead{{masks: init}, {masks: init}, {masks: withCaught}},
			expectReads: 3,
		},
		{
			desc:        "read fails while the signal is held back",
			reads:       []maskRead{{masks: init}, {err: errors.New("no such process")}},
			expectReads: 2,
		},
		{
			desc:         "wait elapsed without a handler",
			reads:        []maskRead{{masks: init}},
			wait:         40 * time.Millisecond,
			readsAtLeast: true,
			expectReads:  2,
		},
		{
			desc:         "context cancelled while the signal is held back",
			reads:        []maskRead{{masks: init}},
			cancelAfter:  40 * time.Millisecond,
			expectErr:    context.Canceled,
			readsAtLeast: true,
			expectReads:  2,
		},
	} {
		t.Run(test.desc, func(t *testing.T) {
			read, reads := fakeMaskReader(test.reads)
			wait := test.wait
			if wait == 0 {
				wait = time.Hour
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if test.cancelAfter > 0 {
				time.AfterFunc(test.cancelAfter, cancel)
			}

			err := holdStopSignal(ctx, read, sigTermBit, 5*time.Millisecond, wait)
			if test.expectErr != nil {
				assert.ErrorIs(t, err, test.expectErr)
			} else {
				assert.NoError(t, err)
			}
			if test.readsAtLeast {
				assert.GreaterOrEqual(t, reads.Load(), test.expectReads)
			} else {
				assert.Equal(t, test.expectReads, reads.Load())
			}
		})
	}
}

func TestWaitForStopSignalDisposition(t *testing.T) {
	// Signals that cannot be caught, and invalid ones, are never held back.
	for _, sig := range []syscall.Signal{syscall.SIGKILL, syscall.SIGSTOP, syscall.SIGCONT, 0, 65} {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		assert.NoError(t, waitForStopSignalDisposition(ctx, uint32(os.Getpid()), sig, time.Hour), "signal %d", sig)
		cancel()
	}

	// A process that cannot be read is not held back.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	assert.NoError(t, waitForStopSignalDisposition(ctx, 0x7fffffff, syscall.SIGTERM, time.Hour))
}
