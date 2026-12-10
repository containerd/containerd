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
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const sigTermBit = uint64(1) << 14

func TestParseProcSignalMasks(t *testing.T) {
	status := "Name:\tpython3\n" +
		"State:\tS (sleeping)\n" +
		"ShdPnd:\t0000000000004000\n" +
		"SigPnd:\t0000000000000001\n" +
		"SigBlk:\t0000000000010000\n" +
		"SigIgn:\t0000000000001000\n" +
		"SigCgt:\t0000000000004002\n" +
		"CapInh:\t0000000000000000\n"

	m, err := parseProcSignalMasks([]byte(status))
	require.NoError(t, err)
	assert.Equal(t, procSignalMasks{
		pending: 0x4001,
		blocked: 0x10000,
		ignored: 0x1000,
		caught:  0x4002,
	}, m)

	_, err = parseProcSignalMasks([]byte("SigBlk:\t0\nSigIgn:\t0\n"))
	assert.Error(t, err, "missing SigCgt")

	_, err = parseProcSignalMasks([]byte("SigBlk:\tzz\nSigIgn:\t0\nSigCgt:\t0\n"))
	assert.Error(t, err, "invalid hex")

	_, err = parseProcSignalMasks(nil)
	assert.Error(t, err, "empty status")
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

func TestDecideResend(t *testing.T) {
	for _, test := range []struct {
		desc        string
		masks       procSignalMasks
		expectSend  bool
		expectDone  bool
		expectDispo bool
	}{
		{
			desc:       "no handler yet keeps resending",
			masks:      procSignalMasks{},
			expectSend: true,
		},
		{
			desc:       "unrelated signals do not count",
			masks:      procSignalMasks{caught: 1 << 1, blocked: 1 << 2, ignored: 1 << 3},
			expectSend: true,
		},
		{
			desc:        "handler installed after the signal was discarded",
			masks:       procSignalMasks{caught: sigTermBit},
			expectSend:  true,
			expectDone:  true,
			expectDispo: true,
		},
		{
			desc:        "ignored signal is never resent",
			masks:       procSignalMasks{ignored: sigTermBit},
			expectDone:  true,
			expectDispo: true,
		},
		{
			desc:        "blocked and pending signal lands on unblock",
			masks:       procSignalMasks{blocked: sigTermBit, pending: sigTermBit},
			expectDone:  true,
			expectDispo: true,
		},
		{
			desc:        "blocked but not pending needs a replacement",
			masks:       procSignalMasks{blocked: sigTermBit},
			expectSend:  true,
			expectDone:  true,
			expectDispo: true,
		},
		{
			desc:        "blocked with a handler and pending",
			masks:       procSignalMasks{blocked: sigTermBit, caught: sigTermBit, pending: sigTermBit},
			expectDone:  true,
			expectDispo: true,
		},
	} {
		t.Run(test.desc, func(t *testing.T) {
			send, done := decideResend(test.masks, sigTermBit)
			assert.Equal(t, test.expectSend, send, "send")
			assert.Equal(t, test.expectDone, done, "done")
			assert.Equal(t, test.expectDispo, test.masks.hasDisposition(sigTermBit), "hasDisposition")
		})
	}
}

func newTestResender(seq []procSignalMasks, readErr, killErr error, window time.Duration) (*stopSignalResender, *atomic.Int32) {
	var (
		reads atomic.Int32
		kills atomic.Int32
	)
	return &stopSignalResender{
		readMasks: func() (procSignalMasks, error) {
			if readErr != nil {
				return procSignalMasks{}, readErr
			}
			i := int(reads.Add(1)) - 1
			if i >= len(seq) {
				i = len(seq) - 1
			}
			return seq[i], nil
		},
		kill: func(context.Context) error {
			kills.Add(1)
			return killErr
		},
		interval: 5 * time.Millisecond,
		window:   window,
	}, &kills
}

func TestStopSignalResender(t *testing.T) {
	for _, test := range []struct {
		desc        string
		seq         []procSignalMasks
		readErr     error
		killErr     error
		window      time.Duration
		cancelAfter time.Duration
		expectKept  bool
		expectKills func(n int32) bool
	}{
		{
			desc:        "handler installed on the second poll",
			seq:         []procSignalMasks{{}, {caught: sigTermBit}},
			window:      time.Minute,
			expectKept:  true,
			expectKills: func(n int32) bool { return n == 2 },
		},
		{
			desc:        "ignored signal is not resent",
			seq:         []procSignalMasks{{ignored: sigTermBit}},
			window:      time.Minute,
			expectKept:  true,
			expectKills: func(n int32) bool { return n == 0 },
		},
		{
			desc:        "blocked and pending signal is not resent",
			seq:         []procSignalMasks{{blocked: sigTermBit, pending: sigTermBit}},
			window:      time.Minute,
			expectKept:  true,
			expectKills: func(n int32) bool { return n == 0 },
		},
		{
			desc:        "blocked but not pending signal is replaced once",
			seq:         []procSignalMasks{{}, {blocked: sigTermBit}},
			window:      time.Minute,
			expectKept:  true,
			expectKills: func(n int32) bool { return n == 2 },
		},
		{
			desc:        "window elapsed without a handler",
			seq:         []procSignalMasks{{}},
			window:      40 * time.Millisecond,
			expectKept:  true,
			expectKills: func(n int32) bool { return n >= 1 },
		},
		{
			desc:        "caller context cancelled",
			seq:         []procSignalMasks{{}},
			window:      time.Hour,
			cancelAfter: 40 * time.Millisecond,
			expectKept:  false,
			expectKills: func(n int32) bool { return n >= 1 },
		},
		{
			desc:        "process is gone",
			readErr:     errors.New("no such process"),
			window:      time.Minute,
			expectKept:  false,
			expectKills: func(n int32) bool { return n == 0 },
		},
		{
			desc:        "resend fails",
			seq:         []procSignalMasks{{}},
			killErr:     errors.New("ttrpc: closed"),
			window:      time.Minute,
			expectKept:  false,
			expectKills: func(n int32) bool { return n == 1 },
		},
	} {
		t.Run(test.desc, func(t *testing.T) {
			r, kills := newTestResender(test.seq, test.readErr, test.killErr, test.window)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if test.cancelAfter > 0 {
				time.AfterFunc(test.cancelAfter, cancel)
			}
			assert.Equal(t, test.expectKept, r.run(ctx, sigTermBit))
			assert.True(t, test.expectKills(kills.Load()), "kills=%d", kills.Load())
		})
	}
}
