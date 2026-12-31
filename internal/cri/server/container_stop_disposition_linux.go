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
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// stopSignalPollInterval is how often the init process is polled while the
// stop signal is held back.
const stopSignalPollInterval = 100 * time.Millisecond

// procSignalMasks holds the signal masks reported in /proc/<pid>/status.
type procSignalMasks struct {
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
		switch key {
		case "NSpid":
			f := strings.Fields(val)
			m.nsInit = len(f) > 0 && f[len(f)-1] == "1"
		case "SigBlk", "SigIgn", "SigCgt":
			v, err := strconv.ParseUint(strings.TrimSpace(val), 16, 64)
			if err != nil {
				return procSignalMasks{}, fmt.Errorf("failed to parse %s: %w", key, err)
			}
			switch key {
			case "SigBlk":
				m.blocked, seen = v, seen|seenBlk
			case "SigIgn":
				m.ignored, seen = v, seen|seenIgn
			default:
				m.caught, seen = v, seen|seenCgt
			}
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

// hasDisposition reports whether a signal sent now is kept by the kernel: it
// is caught, ignored, or blocked by every thread and left pending. A signal
// with none of these is discarded when the target is the init process of a PID
// namespace.
func (m procSignalMasks) hasDisposition(bit uint64) bool {
	return (m.caught|m.ignored|m.blocked)&bit != 0
}

func readProcStatus(path string) (procSignalMasks, error) {
	status, err := os.ReadFile(path)
	if err != nil {
		return procSignalMasks{}, err
	}
	return parseProcSignalMasks(status)
}

// readProcSignalMasks reads the signal masks of the process with the given pid.
func readProcSignalMasks(pid uint32) (procSignalMasks, error) {
	return readProcSignalMasksAt("/proc", pid)
}

func readProcSignalMasksAt(procRoot string, pid uint32) (procSignalMasks, error) {
	dir := filepath.Join(procRoot, strconv.FormatUint(uint64(pid), 10))
	m, err := readProcStatus(filepath.Join(dir, "status"))
	if err != nil {
		return procSignalMasks{}, err
	}
	if m.blocked == 0 {
		return m, nil
	}
	// SigBlk is the mask of a single thread. A signal sent to the process is
	// delivered to any thread that does not block it, so it is only kept
	// pending if every thread blocks it.
	tasks, err := os.ReadDir(filepath.Join(dir, "task"))
	if err != nil {
		return procSignalMasks{}, err
	}
	for _, task := range tasks {
		t, err := readProcStatus(filepath.Join(dir, "task", task.Name(), "status"))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue // the thread exited
			}
			return procSignalMasks{}, err
		}
		m.blocked &= t.blocked
	}
	return m, nil
}

// holdStopSignal returns once the stop signal can be sent without being
// discarded by the kernel. The signal is held back while the process is the
// init of a PID namespace and has no disposition for it, for at most wait.
// If the process state cannot be read, the signal is not held back. It returns
// ctx.Err() if ctx ends while the signal is held back.
func holdStopSignal(ctx context.Context, readMasks func() (procSignalMasks, error), bit uint64, interval, wait time.Duration) error {
	masks, err := readMasks()
	if err != nil || !masks.nsInit || masks.hasDisposition(bit) {
		return nil
	}

	waitCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-waitCtx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
		masks, err := readMasks()
		if err != nil || masks.hasDisposition(bit) {
			return nil
		}
	}
}

// waitForStopSignalDisposition holds the stop signal back until the init
// process of the container has a disposition for it, see holdStopSignal.
func waitForStopSignalDisposition(ctx context.Context, pid uint32, sig syscall.Signal, wait time.Duration) error {
	bit, ok := signalBit(sig)
	if !ok || sig == syscall.SIGKILL || sig == syscall.SIGSTOP || sig == syscall.SIGCONT {
		return nil
	}
	return holdStopSignal(ctx, func() (procSignalMasks, error) {
		return readProcSignalMasks(pid)
	}, bit, stopSignalPollInterval, wait)
}
