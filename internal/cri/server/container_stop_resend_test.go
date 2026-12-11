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

func TestParseProcSignalMasksNSpid(t *testing.T) {
	const masks = "SigBlk:\t0\nSigIgn:\t0\nSigCgt:\t0\n"
	for _, test := range []struct {
		desc   string
		status string
		expect bool
	}{
		{desc: "no NSpid line", status: masks},
		{desc: "process in the initial namespace", status: "NSpid:\t4242\n" + masks},
		{desc: "init of a nested namespace", status: "NSpid:\t4242\t1\n" + masks, expect: true},
		{desc: "init of a doubly nested namespace", status: "NSpid:\t4242\t77\t1\n" + masks, expect: true},
		{desc: "not the init of a nested namespace", status: "NSpid:\t4242\t7\n" + masks},
	} {
		t.Run(test.desc, func(t *testing.T) {
			m, err := parseProcSignalMasks([]byte(test.status))
			require.NoError(t, err)
			assert.Equal(t, test.expect, m.nsInit)
		})
	}
}

var errTestKill = errors.New("ttrpc: closed")

func TestStopSignalSender(t *testing.T) {
	nsInit := func(m procSignalMasks) procSignalMasks {
		m.nsInit = true
		return m
	}
	for _, test := range []struct {
		desc           string
		seq            []procSignalMasks
		readErrAt      int // 1-based index of the read that fails, 0 for none
		killErr        error
		wait           time.Duration
		cancelAfter    time.Duration
		expectErr      error
		expectKills    int32
		expectReleased int32
		minReadsAtKill int32
	}{
		{
			desc:           "not a namespace init is signaled at once",
			seq:            []procSignalMasks{{}},
			wait:           time.Minute,
			expectKills:    1,
			minReadsAtKill: 1,
		},
		{
			desc:           "init that already catches the signal",
			seq:            []procSignalMasks{nsInit(procSignalMasks{caught: sigTermBit})},
			wait:           time.Minute,
			expectKills:    1,
			minReadsAtKill: 1,
		},
		{
			desc:           "init that ignores the signal",
			seq:            []procSignalMasks{nsInit(procSignalMasks{ignored: sigTermBit})},
			wait:           time.Minute,
			expectKills:    1,
			minReadsAtKill: 1,
		},
		{
			desc:           "init that blocks the signal",
			seq:            []procSignalMasks{nsInit(procSignalMasks{blocked: sigTermBit})},
			wait:           time.Minute,
			expectKills:    1,
			minReadsAtKill: 1,
		},
		{
			desc: "handler installed while the signal is held back",
			seq: []procSignalMasks{
				nsInit(procSignalMasks{}),
				nsInit(procSignalMasks{}),
				nsInit(procSignalMasks{caught: sigTermBit}),
			},
			wait:           time.Minute,
			expectKills:    1,
			minReadsAtKill: 3,
		},
		{
			desc: "signal blocked while the signal is held back",
			seq: []procSignalMasks{
				nsInit(procSignalMasks{}),
				nsInit(procSignalMasks{blocked: sigTermBit}),
			},
			wait:           time.Minute,
			expectKills:    1,
			minReadsAtKill: 2,
		},
		{
			desc:           "wait elapsed without a handler",
			seq:            []procSignalMasks{nsInit(procSignalMasks{})},
			wait:           40 * time.Millisecond,
			expectKills:    1,
			minReadsAtKill: 1,
		},
		{
			desc:        "context cancelled while the signal is held back",
			seq:         []procSignalMasks{nsInit(procSignalMasks{})},
			wait:        time.Hour,
			cancelAfter: 40 * time.Millisecond,
			expectErr:   context.Canceled,
		},
		{
			desc:           "initial read fails",
			seq:            []procSignalMasks{nsInit(procSignalMasks{})},
			readErrAt:      1,
			wait:           time.Minute,
			expectKills:    1,
			expectReleased: 1,
			minReadsAtKill: 1,
		},
		{
			desc:           "read fails while the signal is held back",
			seq:            []procSignalMasks{nsInit(procSignalMasks{})},
			readErrAt:      3,
			wait:           time.Minute,
			expectKills:    1,
			expectReleased: 1,
			minReadsAtKill: 3,
		},
		{
			desc:           "kill fails",
			seq:            []procSignalMasks{{}},
			killErr:        errTestKill,
			wait:           time.Minute,
			expectErr:      errTestKill,
			expectKills:    1,
			minReadsAtKill: 1,
		},
		{
			desc:           "kill fails after a read failure",
			seq:            []procSignalMasks{{}},
			readErrAt:      1,
			killErr:        errTestKill,
			wait:           time.Minute,
			expectErr:      errTestKill,
			expectKills:    1,
			minReadsAtKill: 1,
		},
	} {
		t.Run(test.desc, func(t *testing.T) {
			var reads, kills, released, readsAtKill atomic.Int32
			s := &stopSignalSender{
				readMasks: func() (procSignalMasks, error) {
					n := int(reads.Add(1))
					if n == test.readErrAt {
						return procSignalMasks{}, errors.New("no such process")
					}
					return test.seq[min(n, len(test.seq))-1], nil
				},
				kill: func(context.Context) error {
					kills.Add(1)
					readsAtKill.Store(reads.Load())
					return test.killErr
				},
				release:  func() { released.Add(1) },
				interval: 5 * time.Millisecond,
				wait:     test.wait,
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if test.cancelAfter > 0 {
				time.AfterFunc(test.cancelAfter, cancel)
			}
			err := s.send(ctx, sigTermBit)
			if test.expectErr != nil {
				assert.ErrorIs(t, err, test.expectErr)
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, test.expectKills, kills.Load(), "kills")
			assert.Equal(t, test.expectReleased, released.Load(), "released")
			assert.GreaterOrEqual(t, readsAtKill.Load(), test.minReadsAtKill, "reads before the send")
		})
	}
}

func TestSendStopSignalImmediate(t *testing.T) {
	// These signals are sent at once, without looking at the process.
	for _, sig := range []syscall.Signal{syscall.SIGKILL, syscall.SIGSTOP, syscall.SIGCONT} {
		t.Run(sig.String(), func(t *testing.T) {
			var kills, released atomic.Int32
			err := sendStopSignal(context.Background(), 0x7fffffff, sig,
				func(context.Context) error {
					kills.Add(1)
					return nil
				},
				func() { released.Add(1) }, time.Minute)
			assert.NoError(t, err)
			assert.Equal(t, int32(1), kills.Load())
			assert.Zero(t, released.Load())
		})
	}
}
