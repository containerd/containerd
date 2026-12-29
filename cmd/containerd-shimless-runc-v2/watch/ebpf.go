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
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"syscall"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/link"
	"github.com/containerd/containerd/v2/core/mount"
)

var (
	// embed为GO语法，禁止修改
	//go:embed exitsnoop.bpf.o
	progByteCode []byte
)

var (
	bpfPinDir = ".exitsnoop.bpf"

	// ebpfFsType bpf filesystem type
	ebpfFsType          = int64(0xcafe4a11)
	processExitPoint    = "sched_process_exit"
	processExitHookName = "handle_sched_process_exit"
	tracingTaskName     = "tracing_tasks"
	exitedEventName     = "exited_events"
)

// Store trace target task and receive the exited event.
type Store struct {
	tracingTasks *ebpf.Map
	exitedEvents *ebpf.Map

	// NOTE: prevent memory type prog from going to run time GC，field is nil.
	link link.Link
}

func NewStore(bpfRoot string) (*Store, error) {
	if err := ensureRunning(bpfRoot); err != nil {
		return nil, err
	}
	pinDir := filepath.Join(bpfRoot, bpfPinDir)

	tracingTasks, err := ebpf.LoadPinnedMap(filepath.Join(pinDir, tracingTaskName), nil)
	if err != nil {
		return nil, fmt.Errorf("load bpf map %s faild: %w", tracingTaskName, err)
	}
	exitedEvents, err := ebpf.LoadPinnedMap(filepath.Join(pinDir, exitedEventName), nil)
	if err != nil {
		return nil, fmt.Errorf("load bpf map %s faild: %w", exitedEventName, err)
	}
	return &Store{
		tracingTasks: tracingTasks,
		exitedEvents: exitedEvents,
	}, nil
}

func (store *Store) Trace(pid int32, traceEventID uint64) error {
	nsInfo, err := getPidNs(pid)
	if err != nil {
		return fmt.Errorf("failed to get pidns info: %w", err)
	}
	taskInfo := &TraceTask{
		ID:    traceEventID,
		PidNs: nsInfo,
	}
	return store.tracingTasks.Update(pid, taskInfo, ebpf.UpdateAny)
}

func (store *Store) GetTracingTask(pid int32) (*TraceTask, error) {
	task := &TraceTask{}
	err := store.tracingTasks.Lookup(pid, task)
	return task, err
}

func (store *Store) DeleteTracingTask(pid int32) error {
	err := store.tracingTasks.Delete(pid)
	return ignoreNotExistErr(err)
}

func (store *Store) WalkTraceTasks(call func(k uint32, val TraceTask) bool) error {
	return walkBpfMap[uint32, TraceTask](store.exitedEvents, call)
}

func (store *Store) GetExitedEvent(traceEventID uint64) (*ExitStatus, error) {
	status := &ExitStatus{}
	err := store.exitedEvents.Lookup(traceEventID, status)
	return status, err
}

func (store *Store) DeleteExitedEvent(traceEventID uint64) error {
	err := store.exitedEvents.Delete(traceEventID)
	return ignoreNotExistErr(err)
}

func (store *Store) WalkExitedEvents(call func(k uint64, status ExitStatus) bool) error {
	return walkBpfMap[uint64, ExitStatus](store.exitedEvents, call)
}

func (store *Store) Close() error {
	store.tracingTasks.Close()
	store.exitedEvents.Close()
	if store.link != nil {
		store.link.Close()
	}
	return nil
}

// TraceTask is used to trace the target task.
type TraceTask struct {
	// ID identity the pid of task.
	ID uint64
	// PidNs is used to check the pid namespace.
	PidNs PidNs
}

type PidNs struct {
	Dev uint64
	Ino uint64
}

func getPidNs(pid int32) (PidNs, error) {
	f, err := os.Stat(filepath.Join("/proc", strconv.Itoa(int(pid)), "ns", "pid"))
	if err != nil {
		return PidNs{}, err
	}

	return PidNs{
		Dev: (f.Sys().(*syscall.Stat_t)).Dev,
		Ino: (f.Sys().(*syscall.Stat_t)).Ino,
	}, nil
}

// ExitStatus task exit event.
type ExitStatus struct {
	Pid        int32
	ExitCode   int32
	ExitedTime uint64
}

const exitSignalOffset = 128

func (e *ExitStatus) Status() int {
	status := syscall.WaitStatus(e.ExitCode)
	if status.Signaled() {
		return exitSignalOffset + int(status.Signal())
	}
	return status.ExitStatus()
}

// ensureRunning ensure the exitsnoop has been pinned in BPF filesystem.
func ensureRunning(root string) error {
	bpfRootDir := filepath.Join(root, bpfPinDir)

	if err := ensureBPFFsMount(bpfRootDir); err != nil {
		return err
	}

	_, err := os.Stat(filepath.Join(bpfRootDir, processExitHookName))
	if err == nil {
		return nil
	}

	if !os.IsNotExist(err) {
		return err
	}

	if err := removeRedundantEbpf(bpfRootDir); err != nil {
		return err
	}

	if err := os.MkdirAll(bpfRootDir, 0755); err != nil {
		return err
	}

	spec, err := ebpf.LoadCollectionSpecFromReader(bytes.NewReader(progByteCode))
	if err != nil {
		return err
	}

	collection, err := ebpf.NewCollection(spec)
	if err != nil {
		return err
	}
	defer collection.Close()

	l, err := link.AttachRawTracepoint(link.RawTracepointOptions{
		Name:    processExitPoint,
		Program: collection.Programs[processExitHookName],
	})
	if err != nil {
		return err
	}

	pins := []struct {
		name string
		pin  interface {
			Pin(string) error
		}
	}{
		{tracingTaskName, collection.Maps[tracingTaskName]},
		{exitedEventName, collection.Maps[exitedEventName]},
		{processExitHookName, l},
	}
	for _, obj := range pins {
		if err := obj.pin.Pin(filepath.Join(bpfRootDir, obj.name)); err != nil {
			return err
		}
	}
	return err
}

func ensureBPFFsMount(dir string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	flag, err := isEbpfFs(dir)
	if err != nil {
		return err
	}
	if !flag {
		return mountEbpf(dir)
	}
	return nil
}

func isEbpfFs(dir string) (bool, error) {
	stat := syscall.Statfs_t{}
	if err := syscall.Statfs(dir, &stat); err != nil {
		return false, err
	}

	switch stat.Type {
	case ebpfFsType:
		return true, nil
	default:
		return false, nil
	}
}

func mountEbpf(dir string) error {
	m := mount.Mount{
		Type:   "bpf",
		Source: "bpf",
		Options: []string{
			"rw", "nosuid", "nodev", "noexec", "relatime", "mode=700",
		},
	}
	return m.Mount(dir)
}

func removeRedundantEbpf(dir string) error {
	for _, name := range []string{
		processExitHookName,
		tracingTaskName,
		exitedEventName,
	} {
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func walkBpfMap[K any, V any](maps *ebpf.Map, call func(k K, name V) bool) error {

	var nextKey K
	var value V

	if err := maps.NextKey(nil, &nextKey); err != nil {
		return ignoreNotExistErr(err)
	}
	currentKey := nextKey
	// 遍历 map 中所有的键
	for {
		// 获取下一个键
		if err := maps.NextKey(&currentKey, &nextKey); err != nil {
			return ignoreNotExistErr(err)
		}

		// 通过键查找对应的值
		if err := maps.Lookup(&nextKey, &value); err == nil {
			if call(nextKey, value) {
				maps.Delete(nextKey)
			}
		}
		// 更新 key，继续遍历
		currentKey = nextKey
	}
}

func ignoreNotExistErr(err error) error {
	if errors.Is(err, ebpf.ErrKeyNotExist) {
		return nil
	}
	return err
}
