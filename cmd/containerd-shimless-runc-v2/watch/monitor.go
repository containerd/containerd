// Package watch provides process monitoring capabilities using eBPF
package watch

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cilium/ebpf"
	"github.com/containerd/go-runc"
	"github.com/containerd/log"
)

var (
	// unexpectedExitCode  failed to get correct exit code.
	unexpectedExitCode = 255
)

// Monitor watches container processes and handles exit events
type Monitor struct {
	sync.Mutex
	ctx           context.Context
	nextTraceId   uint64
	poller        *PidFdPoller
	ebpfStore     *Store
	exits         chan runc.Exit
	tmpExistTasks map[int]uint64
	inited        bool
}

// NewMonitor creates a new process monitor instance
func NewMonitor(ctx context.Context, rootDir string) (_ *Monitor, retErr error) {
	poller, err := NewPidFdPoller()
	if err != nil {
		return nil, err
	}
	closeWithLog := func(name string, r io.Closer) {
		if retErr != nil {
			if err = r.Close(); err != nil {
				log.G(ctx).WithError(err).Errorf("failed to close %s:%s", name, err)
			}
		}
	}
	defer closeWithLog("poller", poller)
	ebpfStore, err := NewStore(rootDir)
	if err != nil {
		return nil, err
	}
	defer closeWithLog("ebpfStore", ebpfStore)
	m := &Monitor{
		ctx:           ctx,
		poller:        poller,
		ebpfStore:     ebpfStore,
		exits:         make(chan runc.Exit, 1024),
		tmpExistTasks: make(map[int]uint64, 1024),
		inited:        false,
	}
	go func() {
		if err = m.poller.Run(); err != nil {
			log.G(ctx).WithError(err).Errorf("fatal err: failed to pid poller:%s", err)
			m.Lock()
			m.inited = false
			m.Unlock()
		}
	}()
	return m, nil
}

// FinishInit completes monitor initialization and processes pending events
func (m *Monitor) FinishInit() {
	m.Lock()
	defer m.Unlock()
	for _, v := range m.tmpExistTasks {
		if v > m.nextTraceId {
			m.nextTraceId = v
		}
	}
	m.ebpfStore.WalkExitedEvents(func(k uint64, status ExitStatus) bool {
		m.sendExitEvent(int(status.Pid), status.Status(), time.UnixMilli(int64(status.ExitedTime)))
		log.G(m.ctx).Warnf("xxxxxxxxxxxx %d ExitStatus: %v", k, status)
		return true
	})
	m.ebpfStore.WalkTraceTasks(func(k uint32, val TraceTask) bool {
		_, ok := m.tmpExistTasks[int(k)]
		log.G(m.ctx).Warnf("xxxxxxxxxxxx %d TraceTask: %v %v", k, ok, val)
		return !ok
	})
	m.tmpExistTasks = map[int]uint64{}
	m.inited = true
}

// Tracer represents a process being monitored
type Tracer interface {
	ID() string
	TraceEventID() uint64
	Pid() int
}

// NextTraceEventID generates a new unique tracing event ID
func (m *Monitor) NextTraceEventID() uint64 {
	m.Lock()
	defer m.Unlock()
	m.nextTraceId++
	return m.nextTraceId
}

// ReTrace checks process is alive and starts to trace exit event after containerd restart.
func (m *Monitor) ReTrace(tracer Tracer) (retErr error) {
	m.Lock()
	defer m.Unlock()
	if m.inited == true {
		return fmt.Errorf("can't reload again after finish reload")
	}
	pid := tracer.Pid()
	eventID := tracer.TraceEventID()

	event, err := m.ebpfStore.GetExitedEvent(eventID)
	if err == nil {
		m.sendExitEvent(pid, event.Status(), time.UnixMilli(int64(event.ExitedTime)))
		if err := m.DeleteExitedEvent(eventID); err != nil {
			log.G(m.ctx).WithError(err).Warnf("failure delete exit event for %d", eventID)
		}
		return nil
	}
	if !errors.Is(err, ebpf.ErrKeyNotExist) {
		m.sendExitEvent(pid, unexpectedExitCode, time.Now())
		return fmt.Errorf("get exit event failure: %s", err)
	}
	if retErr = m.traceProcess(tracer); retErr != nil {
		m.flushExitedEvent(eventID, pid)
	}
	return retErr
}

// TraceProcess checks process is alive and starts to trace exit event.
func (m *Monitor) TraceProcess(tracer Tracer) (retErr error) {
	m.Lock()
	defer m.Unlock()
	if !m.inited {
		return fmt.Errorf("can't trace process before finish reload")
	}
	return m.traceProcess(tracer)
}

func (m *Monitor) traceProcess(tracer Tracer) (retErr error) {
	eventID := tracer.TraceEventID()
	pid := int32(tracer.Pid())

	fd, err := OpenPidFd(tracer.Pid(), 0)
	if err != nil {
		return fmt.Errorf("failed to open pidfd for %d: %w", pid, err)
	}
	defer func() {
		if retErr != nil {
			fd.Close()
		}
	}()

	if err = m.ebpfStore.Trace(pid, eventID); err != nil {
		return fmt.Errorf("failed to insert taskinfo for %d: %w", pid, err)
	}
	defer func() {
		if retErr != nil {
			m.ebpfStore.DeleteTracingTask(pid)
			if derr := m.DeleteExitedEvent(eventID); derr != nil {
				log.G(m.ctx).WithError(derr).Warn("failed to delete exit event")
			}
		}
	}()

	// check it alive again.
	if err = fd.SendSignal(0, 0); err != nil {
		return err
	}

	if err = m.poller.Register(fd, func() {
		m.flushExitedEvent(eventID, int(pid))
	}); err != nil {
		return err
	}
	return nil
}

// Subscribe returns a channel for receiving process exit events
func (m *Monitor) Subscribe() chan runc.Exit {
	return m.exits
}

// DeleteExitedEvent removes a recorded exit event
func (m *Monitor) DeleteExitedEvent(traceEventID uint64) error {
	return m.ebpfStore.DeleteExitedEvent(traceEventID)
}

func (m *Monitor) sendExitEvent(pid int, status int, timestamp time.Time) {
	log.G(m.ctx).Warnf("process %d exit status: %d,  exitTime: %s ", pid, status, timestamp.String())
	m.exits <- runc.Exit{
		Timestamp: timestamp,
		Pid:       pid,
		Status:    status,
	}
}

func (m *Monitor) flushExitedEvent(traceEventID uint64, pid int) {
	event, err := m.ebpfStore.GetExitedEvent(traceEventID)
	if err != nil {
		log.G(m.ctx).WithError(err).Warnf("faliure get exit event for process %d", pid)
		m.sendExitEvent(int(pid), unexpectedExitCode, time.Now())
	}
	m.sendExitEvent(pid, event.Status(), time.UnixMilli(int64(event.ExitedTime)))
	m.ebpfStore.DeleteExitedEvent(traceEventID)
}

// Close shuts down the monitor and releases resources
func (m *Monitor) Close() error {
	m.Lock()
	defer m.Unlock()
	close(m.exits)
	m.poller.Close()
	m.ebpfStore.Close()
	m.inited = false
	return nil
}

const stderrFileNo = 2

func checkRuncInitAlive(init Tracer) error {
	var (
		id  = init.ID()
		pid = init.Pid()

		execFIFO  = fmt.Sprintf("/%s/exec.fifo", id)
		procFDDir = filepath.Join("/proc", strconv.Itoa(pid), "fd")
	)

	fdInfos, err := os.ReadDir(procFDDir)
	if err != nil {
		return fmt.Errorf("failed to read %v: %w", procFDDir, err)
	}

	for _, fdInfo := range fdInfos {
		fd, err := strconv.Atoi(fdInfo.Name())
		if err != nil {
			return err
		}

		if fd <= stderrFileNo {
			continue
		}

		realPath, err := os.Readlink(filepath.Join(procFDDir, fdInfo.Name()))
		if err != nil {
			return fmt.Errorf("failed to readlink: %w", err)
		}

		if strings.HasSuffix(realPath, execFIFO) {
			return nil
		}
	}
	return fmt.Errorf("process %v maybe not valid runc-init", pid)
}

const traceEventIDFile = ".trace_id.binary"

// WriteTraceEventID persists a tracing event ID to disk
func WriteTraceEventID(path string, eventID uint64) error {
	var value [8]byte
	binary.LittleEndian.PutUint64(value[:], eventID)

	return os.WriteFile(filepath.Join(path, traceEventIDFile), value[:], 0600)
}

// ReadTraceEventID retrieves a tracing event ID from disk
func ReadTraceEventID(path string) (uint64, error) {
	value, err := os.ReadFile(filepath.Join(path, traceEventIDFile))
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint64(value), nil
}
