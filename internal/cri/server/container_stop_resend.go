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
	// stopSignalPollInterval is how often the init process is polled while
	// the stop signal is held back.
	stopSignalPollInterval = 100 * time.Millisecond
	// stopSignalWaitWindow bounds how long the stop signal is held back
	// waiting for the init process to install a disposition for it.
	stopSignalWaitWindow = 5 * time.Second
)

// procSignalMasks holds the signal masks reported in /proc/<pid>/status.
type procSignalMasks struct {
	pending uint64 // SigPnd | ShdPnd
	blocked uint64 // SigBlk
	ignored uint64 // SigIgn
	caught  uint64 // SigCgt
	nsInit  bool   // the process is the init of its PID namespace (last NSpid is 1)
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
		if key == "NSpid" {
			f := strings.Fields(val)
			m.nsInit = len(f) > 0 && f[len(f)-1] == "1"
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

// readProcSignalMasks reads the signal masks of the process with the given pid.
func readProcSignalMasks(pid uint32) (procSignalMasks, error) {
	status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return procSignalMasks{}, err
	}
	return parseProcSignalMasks(status)
}

// stopSignalSender sends a stop signal to a task.
type stopSignalSender struct {
	readMasks func() (procSignalMasks, error)
	kill      func(ctx context.Context) error
	release   func()
	interval  time.Duration
	wait      time.Duration
}

// send delivers the signal exactly once.
//
// The kernel discards a signal with default action that is sent to the init
// process of a PID namespace before it has installed a disposition for it.
// A disposition seen after the send cannot tell a delivered signal from a
// discarded one, so the disposition is observed before sending: the signal
// is held back until the process has a disposition for it, or until wait
// elapses, whichever comes first. A process that is not a namespace init gets
// the signal immediately.
//
// If the process state cannot be read, the signal is sent and release is
// called, so that a later request can send it again. If ctx ends while the
// signal is held back, nothing is sent and ctx.Err() is returned.
func (s *stopSignalSender) send(ctx context.Context, bit uint64) error {
	masks, err := s.readMasks()
	if err != nil {
		return s.sendUnverified(ctx)
	}
	if !masks.nsInit || masks.hasDisposition(bit) {
		return s.kill(ctx)
	}

	waitCtx, cancel := context.WithTimeout(ctx, s.wait)
	defer cancel()
	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()
	for {
		select {
		case <-waitCtx.Done():
			if err := ctx.Err(); err != nil {
				return err
			}
			// No disposition appeared in time, send as before.
			return s.kill(ctx)
		case <-ticker.C:
		}
		masks, err := s.readMasks()
		if err != nil {
			return s.sendUnverified(ctx)
		}
		if masks.hasDisposition(bit) {
			return s.kill(ctx)
		}
	}
}

// sendUnverified sends the signal when delivery cannot be verified and lets a
// later request send it again.
func (s *stopSignalSender) sendUnverified(ctx context.Context) error {
	if err := s.kill(ctx); err != nil {
		return err
	}
	s.release()
	return nil
}

// sendStopSignal sends sig to the process with the given pid using kill, see
// stopSignalSender.send. release is called when the signal may not have landed.
func sendStopSignal(ctx context.Context, pid uint32, sig syscall.Signal, kill func(context.Context) error, release func(), wait time.Duration) error {
	bit, ok := signalBit(sig)
	if !ok || sig == syscall.SIGKILL || sig == syscall.SIGSTOP || sig == syscall.SIGCONT {
		return kill(ctx)
	}
	s := &stopSignalSender{
		readMasks: func() (procSignalMasks, error) { return readProcSignalMasks(pid) },
		kill:      kill,
		release:   release,
		interval:  stopSignalPollInterval,
		wait:      wait,
	}
	return s.send(ctx, bit)
}
