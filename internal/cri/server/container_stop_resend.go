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
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	// stopSignalResendInterval is how often the init process is polled while
	// the stop signal may have been discarded by the kernel.
	stopSignalResendInterval = 100 * time.Millisecond
	// stopSignalResendWindow bounds the resend loop to the startup phase of
	// the init process.
	stopSignalResendWindow = 5 * time.Second
)

// procSignalMasks holds the signal masks reported in /proc/<pid>/status.
type procSignalMasks struct {
	pending uint64 // SigPnd | ShdPnd
	blocked uint64 // SigBlk
	ignored uint64 // SigIgn
	caught  uint64 // SigCgt
}

// parseProcSignalMasks extracts the signal masks from the content of
// /proc/<pid>/status.
func parseProcSignalMasks(status []byte) (procSignalMasks, error) {
	const (
		seenBlk = 1 << iota
		seenIgn
		seenCgt
		seenAll = seenBlk | seenIgn | seenCgt
	)
	var (
		m    procSignalMasks
		seen int
	)
	sc := bufio.NewScanner(bytes.NewReader(status))
	for sc.Scan() {
		key, val, ok := strings.Cut(sc.Text(), ":")
		if !ok {
			continue
		}
		switch key {
		case "SigBlk", "SigIgn", "SigCgt", "SigPnd", "ShdPnd":
		default:
			continue
		}
		v, err := strconv.ParseUint(strings.TrimSpace(val), 16, 64)
		if err != nil {
			return procSignalMasks{}, fmt.Errorf("failed to parse %s: %w", key, err)
		}
		switch key {
		case "SigBlk":
			m.blocked, seen = v, seen|seenBlk
		case "SigIgn":
			m.ignored, seen = v, seen|seenIgn
		case "SigCgt":
			m.caught, seen = v, seen|seenCgt
		default:
			m.pending |= v
		}
	}
	if err := sc.Err(); err != nil {
		return procSignalMasks{}, err
	}
	if seen != seenAll {
		return procSignalMasks{}, errors.New("signal masks not found in process status")
	}
	return m, nil
}

// signalBit returns the bit of sig in a /proc signal mask.
func signalBit(sig syscall.Signal) (uint64, bool) {
	if sig < 1 || sig > 64 {
		return 0, false
	}
	return 1 << (uint(sig) - 1), true
}

// hasDisposition reports whether a signal sent now is kept by the kernel:
// it is caught, blocked (left pending) or ignored. A signal with none of these
// is discarded when the target is the init process of a PID namespace.
func (m procSignalMasks) hasDisposition(bit uint64) bool {
	return (m.caught|m.blocked|m.ignored)&bit != 0
}

// decideResend tells, for a stop signal that was sent while the init process
// had no disposition for it, whether the signal must be sent again and
// whether the resend loop can stop.
func decideResend(m procSignalMasks, bit uint64) (send, done bool) {
	switch {
	case m.ignored&bit != 0:
		// The signal can never land, resending is pointless.
		return false, true
	case m.blocked&bit != 0:
		if m.pending&bit != 0 {
			// Queued, delivered when the process unblocks it.
			return false, true
		}
		// The original was discarded before the signal got blocked. Queue
		// a replacement.
		return true, true
	case m.caught&bit != 0:
		// The handler was installed after the original was discarded.
		return true, true
	default:
		// No handler yet, keep watching.
		return true, false
	}
}

// readProcSignalMasks reads the signal masks of the process with the given pid.
func readProcSignalMasks(pid uint32) (procSignalMasks, error) {
	status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return procSignalMasks{}, err
	}
	return parseProcSignalMasks(status)
}

// stopSignalResender sends a stop signal again while the init process has
// not installed a disposition for it yet.
type stopSignalResender struct {
	readMasks func() (procSignalMasks, error)
	kill      func(ctx context.Context) error
	interval  time.Duration
	window    time.Duration
}

// run resends the signal until the kernel is known to keep it or the window
// elapses. kill is bound by the window, so a slow shim cannot hold run past
// it.
//
// It returns true if the signal is kept by the kernel, or if the window
// elapsed without the process ever installing a disposition: resending to
// a process that does not want the signal is pointless. It returns false if
// ctx ended, the process is gone or a resend failed, in which case the
// caller should allow a later request to send the signal again.
func (r *stopSignalResender) run(ctx context.Context, bit uint64) bool {
	windowCtx, cancel := context.WithTimeout(ctx, r.window)
	defer cancel()

	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return false
		case <-windowCtx.Done():
			return ctx.Err() == nil
		case <-ticker.C:
		}

		masks, err := r.readMasks()
		if err != nil {
			return false
		}
		send, done := decideResend(masks, bit)
		if send {
			if err := r.kill(windowCtx); err != nil {
				return false
			}
		}
		if done {
			return true
		}
	}
}

// startStopSignalResend resends sig to the init process with the given pid in
// the background if the process has no disposition (handler, block or ignore)
// for it. It must be called after the initial signal was sent: no
// disposition at that point means the kernel discarded the signal, while a
// disposition means the signal landed and resending would deliver it twice.
//
// release is called when the signal may not have landed: the request context
// ended or a resend failed. It is not called when the returned stop function
// ends the loop, as the container stopped or the grace period is over.
//
// The returned function stops the resend loop and waits for it to finish.
func startStopSignalResend(ctx context.Context, pid uint32, sig syscall.Signal, kill func(context.Context) error, release func()) (stop func()) {
	bit, ok := signalBit(sig)
	if !ok {
		return func() {}
	}
	masks, err := readProcSignalMasks(pid)
	if err != nil || masks.hasDisposition(bit) {
		return func() {}
	}

	r := &stopSignalResender{
		readMasks: func() (procSignalMasks, error) { return readProcSignalMasks(pid) },
		kill:      kill,
		interval:  stopSignalResendInterval,
		window:    stopSignalResendWindow,
	}
	rctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if !r.run(rctx, bit) && (rctx.Err() == nil || ctx.Err() != nil) {
			release()
		}
	}()
	return func() {
		cancel()
		<-done
	}
}
