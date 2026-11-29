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
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// stopSignalResendInterval is how often the stop signal is resent while the
// container's init process has not installed a handler for it yet.
const stopSignalResendInterval = 100 * time.Millisecond

// stopSignalResendWindow bounds the resend loop to the container startup
// window. Resending for the whole grace period would cost one shim round trip
// plus one runc kill process per resend, so the loop gives up after this
// window and the normal wait for the rest of the grace period takes over.
const stopSignalResendWindow = 5 * time.Second

// stopSignalAction says what to do with the stop signal after reading the
// init process' signal masks.
type stopSignalAction int

const (
	// stopSignalResend means the signal has no handler, is not blocked and
	// is not ignored: resend it and keep watching.
	stopSignalResend stopSignalAction = iota
	// stopSignalResendOnce means a handler is installed: resend once, the
	// resend is caught for sure, then stop watching.
	stopSignalResendOnce
	// stopSignalStop means the signal is blocked (it stays pending and lands
	// once unblocked) or ignored (it never lands): stop watching.
	stopSignalStop
)

// stopSignalActionForSignal decides what to do with sig from the init
// process' SigBlk, SigCgt and SigIgn masks. Bit n-1 of a mask stands for
// signal n.
func stopSignalActionForSignal(sig syscall.Signal, blk, cgt, ign uint64) stopSignalAction {
	if sig < 1 || sig > 64 {
		return stopSignalStop
	}
	bit := uint64(1) << (uint(sig) - 1)
	switch {
	case ign&bit != 0:
		return stopSignalStop
	case blk&bit != 0:
		return stopSignalStop
	case cgt&bit != 0:
		return stopSignalResendOnce
	default:
		return stopSignalResend
	}
}

// parseProcStatusSignalMasks parses the SigBlk, SigCgt and SigIgn masks out
// of a /proc/<pid>/status dump. The masks are hex; bit n-1 stands for
// signal n. Missing fields parse as zero.
func parseProcStatusSignalMasks(status []byte) (blk, cgt, ign uint64, err error) {
	for _, line := range strings.Split(string(status), "\n") {
		field, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		value = strings.TrimSpace(value)
		var target *uint64
		switch field {
		case "SigBlk":
			target = &blk
		case "SigCgt":
			target = &cgt
		case "SigIgn":
			target = &ign
		default:
			continue
		}
		*target, err = strconv.ParseUint(value, 16, 64)
		if err != nil {
			return 0, 0, 0, fmt.Errorf("parse %s %q: %w", field, value, err)
		}
	}
	return blk, cgt, ign, nil
}

// readProcStatusSignalMasks reads the SigBlk, SigCgt and SigIgn masks of pid
// from /proc.
func readProcStatusSignalMasks(pid int) (blk, cgt, ign uint64, err error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return 0, 0, 0, err
	}
	return parseProcStatusSignalMasks(data)
}

// resendStopSignal resends sig to the container's init process while it has
// not installed a handler for the signal yet.
//
// When StopContainer lands right after StartContainer returns, the first
// signal can reach PID 1 before the process installs its handler, and the
// kernel discards a default-action signal sent to a PID namespace init. The
// container then runs until the SIGKILL at the end of the grace period.
// This loop watches the init process' signal masks and resends the signal
// until a handler is installed (one final resend, which is caught for sure),
// the signal is blocked or ignored (resending is pointless), the container
// stops, or the startup window ends. The caller still waits out the rest of
// the grace period afterwards, and ctx bounds the whole loop.
func resendStopSignal(ctx context.Context, stopped <-chan struct{}, pid uint32, sig syscall.Signal, kill func(context.Context, syscall.Signal) error, readMasks func(int) (uint64, uint64, uint64, error), interval, window time.Duration) {
	if pid == 0 {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	deadline := time.NewTimer(window)
	defer deadline.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-stopped:
			return
		case <-deadline.C:
			return
		case <-ticker.C:
			blk, cgt, ign, err := readMasks(int(pid))
			if err != nil {
				// The process is gone (or its /proc entry with it);
				// the wait for the container stop observes the exit.
				return
			}
			switch stopSignalActionForSignal(sig, blk, cgt, ign) {
			case stopSignalStop:
				return
			case stopSignalResendOnce:
				// Best effort: the wait below observes the outcome.
				_ = kill(ctx, sig)
				return
			case stopSignalResend:
				if err := kill(ctx, sig); err != nil {
					// The task is gone or the shim is gone; the wait
					// below observes it.
					return
				}
			}
		}
	}
}
