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

package watch

import (
	"errors"
	"fmt"
	"sync"

	"golang.org/x/sys/unix"
)

const maxEpollEvents = 1024
const epollWaitBlock = -1

// CallBack defines a function type for process exit callbacks
type CallBack func()

// PidFD represents a process file descriptor
type PidFD int

// OpenPidFd creates a pidfd for monitoring a process
func OpenPidFd(pid int, flags int) (PidFD, error) {
	rawFD, err := unix.PidfdOpen(pid, flags)
	if err != nil {
		return -1, err
	}
	return PidFD(rawFD), nil
}

// SendSignal sends a signal to the monitored process
func (fd PidFD) SendSignal(signal unix.Signal, flags int) error {
	return unix.PidfdSendSignal(int(fd), signal, nil, flags)
}

// Close releases the pidfd resources
func (fd PidFD) Close() error {
	return unix.Close(int(fd))
}

// PidFdPoller used to watch PID file descriptors.
// When the process refers to terminates, the PidFD will close and the callback will invoke.
type PidFdPoller struct {
	mu        sync.Mutex
	fd        int
	callBacks map[PidFD]CallBack
}

// NewPidFdPoller creates a new process monitor instance
func NewPidFdPoller() (*PidFdPoller, error) {
	fd, err := unix.EpollCreate1(unix.EPOLL_CLOEXEC)
	if err != nil {
		return nil, err
	}

	return &PidFdPoller{
		fd:        fd,
		callBacks: make(map[PidFD]CallBack),
	}, nil
}

// Register watch fd and register the CallBack for it
func (e *PidFdPoller) Register(fd PidFD, callback CallBack) error {
	e.mu.Lock()
	defer e.mu.Unlock()

	if _, ok := e.callBacks[fd]; ok {
		return fmt.Errorf("the fd %v exists", fd)
	}

	// fd 可读事件
	ev := unix.EpollEvent{
		Events: unix.EPOLLIN,
		Fd:     int32(fd),
	}

	if err := unix.EpollCtl(e.fd, unix.EPOLL_CTL_ADD, int(fd), &ev); err != nil {
		return fmt.Errorf("fail to watch fd %w", err)
	}

	e.callBacks[fd] = callback
	return nil
}

// Run starts to watch the event on PID file descriptor.
func (e *PidFdPoller) Run() error {
	events := make([]unix.EpollEvent, maxEpollEvents)
	for {
		n, err := unix.EpollWait(e.fd, events, epollWaitBlock)
		if err != nil {
			// EINTR: interrupted by a signal handler
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return fmt.Errorf("fail to wait pidfd events %w", err)
		}

		for i := range n {
			fd := PidFD(events[i].Fd)

			err := unix.EpollCtl(e.fd, unix.EPOLL_CTL_DEL, int(fd), &unix.EpollEvent{})
			if err != nil {
				return fmt.Errorf("fail to remove pidfd from interest list: %w", err)
			}

			e.mu.Lock()
			onClose := e.callBacks[fd]
			delete(e.callBacks, fd)
			e.mu.Unlock()
			fd.Close()
			go func() {
				onClose()
			}()
		}
	}
}

// Close stops the monitor
func (e *PidFdPoller) Close() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	unix.Close(e.fd)
	e.fd = -1
	return nil
}
