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
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseProcStatusSignalMasks(t *testing.T) {
	status := `Name:	python3
State:	S (sleeping)
Pid:	42
SigQ:	1/31638
SigPnd:	0000000000000000
SigBlk:	0000000000000002
SigIgn:	0000000000000001
SigCgt:	0000000000004000
CapInh:	0000000000000000
`
	blk, cgt, ign, err := parseProcStatusSignalMasks([]byte(status))
	require.NoError(t, err)
	// Bit n-1 stands for signal n: SigBlk has bit 1 (SIGINT),
	// SigIgn has bit 0 (SIGHUP), SigCgt has bit 14 (SIGTERM).
	assert.Equal(t, uint64(1<<1), blk)
	assert.Equal(t, uint64(1<<14), cgt)
	assert.Equal(t, uint64(1<<0), ign)

	blk, cgt, ign, err = parseProcStatusSignalMasks([]byte("Name:\tfoo\nState:\tR (running)\n"))
	require.NoError(t, err)
	assert.Equal(t, uint64(0), blk)
	assert.Equal(t, uint64(0), cgt)
	assert.Equal(t, uint64(0), ign)

	_, _, _, err = parseProcStatusSignalMasks([]byte("SigBlk:\tzzzz\n"))
	assert.Error(t, err)
}

func TestStopSignalActionForSignal(t *testing.T) {
	const sigterm = syscall.SIGTERM // 15, mask bit 14
	const sigtermBit = uint64(1 << 14)
	for _, test := range []struct {
		desc       string
		sig        syscall.Signal
		blk, cgt   uint64
		ign        uint64
		wantAction stopSignalAction
	}{
		{
			desc:       "no handler, not blocked, not ignored: resend",
			sig:        sigterm,
			wantAction: stopSignalResend,
		},
		{
			desc:       "handler installed: resend once",
			sig:        sigterm,
			cgt:        sigtermBit,
			wantAction: stopSignalResendOnce,
		},
		{
			desc:       "blocked: stop, the signal stays pending",
			sig:        sigterm,
			blk:        sigtermBit,
			wantAction: stopSignalStop,
		},
		{
			desc:       "ignored: stop, the signal never lands",
			sig:        sigterm,
			ign:        sigtermBit,
			wantAction: stopSignalStop,
		},
		{
			desc:       "blocked and caught: stop, it lands on unblock",
			sig:        sigterm,
			blk:        sigtermBit,
			cgt:        sigtermBit,
			wantAction: stopSignalStop,
		},
		{
			desc:       "other signals' bits set: resend",
			sig:        sigterm,
			blk:        1 << 1,
			cgt:        1 << 2,
			ign:        1 << 0,
			wantAction: stopSignalResend,
		},
		{
			desc:       "signal out of mask range: stop",
			sig:        syscall.Signal(65),
			wantAction: stopSignalStop,
		},
		{
			desc:       "signal zero: stop",
			sig:        syscall.Signal(0),
			wantAction: stopSignalStop,
		},
	} {
		t.Run(test.desc, func(t *testing.T) {
			assert.Equal(t, test.wantAction, stopSignalActionForSignal(test.sig, test.blk, test.cgt, test.ign))
		})
	}
}

// maskSeq returns the masks at each step, sticking at the last one.
func maskSeq(t *testing.T, seq [][3]uint64) func(int) (uint64, uint64, uint64, error) {
	t.Helper()
	i := 0
	return func(int) (uint64, uint64, uint64, error) {
		m := seq[i]
		if i < len(seq)-1 {
			i++
		}
		return m[0], m[1], m[2], nil
	}
}

func TestResendStopSignal(t *testing.T) {
	const sigterm = syscall.SIGTERM // 15, mask bit 14
	const sigtermBit = uint64(1 << 14)
	zero := [3]uint64{0, 0, 0}
	caught := [3]uint64{0, sigtermBit, 0}
	blocked := [3]uint64{sigtermBit, 0, 0}
	ignored := [3]uint64{0, 0, sigtermBit}

	for _, test := range []struct {
		desc      string
		pid       uint32
		masks     func(int) (uint64, uint64, uint64, error)
		killErr   error
		stopped   bool
		interval  time.Duration
		window    time.Duration
		wantKills int
	}{
		{
			desc:      "no handler then handler installed: resend, then once more and stop",
			pid:       42,
			masks:     maskSeq(t, [][3]uint64{zero, caught}),
			interval:  10 * time.Millisecond,
			window:    time.Second,
			wantKills: 2,
		},
		{
			desc:      "blocked from the start: no resend",
			pid:       42,
			masks:     maskSeq(t, [][3]uint64{blocked}),
			interval:  10 * time.Millisecond,
			window:    time.Second,
			wantKills: 0,
		},
		{
			desc:      "ignored from the start: no resend",
			pid:       42,
			masks:     maskSeq(t, [][3]uint64{ignored}),
			interval:  10 * time.Millisecond,
			window:    time.Second,
			wantKills: 0,
		},
		{
			desc:      "proc entry gone: no resend",
			pid:       42,
			masks:     func(int) (uint64, uint64, uint64, error) { return 0, 0, 0, errors.New("no such process") },
			interval:  10 * time.Millisecond,
			window:    time.Second,
			wantKills: 0,
		},
		{
			desc:      "kill fails: give up after the failed resend",
			pid:       42,
			masks:     maskSeq(t, [][3]uint64{zero}),
			killErr:   errors.New("shim gone"),
			interval:  10 * time.Millisecond,
			window:    time.Second,
			wantKills: 1,
		},
		{
			desc:      "container stopped: no resend",
			pid:       42,
			masks:     maskSeq(t, [][3]uint64{zero}),
			stopped:   true,
			interval:  100 * time.Millisecond,
			window:    time.Second,
			wantKills: 0,
		},
		{
			desc:      "no pid: no resend",
			pid:       0,
			masks:     maskSeq(t, [][3]uint64{zero}),
			interval:  10 * time.Millisecond,
			window:    time.Second,
			wantKills: 0,
		},
	} {
		t.Run(test.desc, func(t *testing.T) {
			kills := 0
			kill := func(context.Context, syscall.Signal) error {
				kills++
				return test.killErr
			}
			stopped := make(chan struct{})
			if test.stopped {
				close(stopped)
			}
			resendStopSignal(context.Background(), stopped, test.pid, sigterm, kill, test.masks, test.interval, test.window)
			assert.Equal(t, test.wantKills, kills)
		})
	}

	t.Run("no handler: resends until the window ends", func(t *testing.T) {
		kills := 0
		kill := func(context.Context, syscall.Signal) error {
			kills++
			return nil
		}
		start := time.Now()
		resendStopSignal(context.Background(), make(chan struct{}), 42, sigterm, kill,
			maskSeq(t, [][3]uint64{zero}), 10*time.Millisecond, 35*time.Millisecond)
		elapsed := time.Since(start)
		assert.GreaterOrEqual(t, kills, 1)
		assert.GreaterOrEqual(t, elapsed, 30*time.Millisecond)
		assert.Less(t, elapsed, 2*time.Second)
	})
}
