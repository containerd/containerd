//go:build !windows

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

package process

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/containerd/console"
	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/pkg/oci"
	google_protobuf "github.com/containerd/containerd/v2/pkg/protobuf/types"
	"github.com/containerd/containerd/v2/pkg/shim/podoperation"
	"github.com/containerd/containerd/v2/pkg/stdio"
	"github.com/containerd/errdefs"
	"github.com/containerd/fifo"
	runc "github.com/containerd/go-runc"
	"github.com/containerd/log"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/opencontainers/selinux/go-selinux/label"
	"golang.org/x/sys/unix"
)

// Init represents an initial process for a container
type checkpointRestore struct {
	cancel context.CancelFunc
	done   chan struct{}
}

type Init struct {
	wg        sync.WaitGroup
	initState initState

	// mu is used to ensure that `Start()` and `Exited()` calls return in
	// the right order when invoked in separate goroutines.
	// This is the case within the shim implementation as it makes use of
	// the reaper interface.
	//
	// mu is intentionally released for most of delete, which is slow, so
	// that Status, ExitStatus and ExitedAt, which take mu directly, do not
	// wait for it. Every method that changes the process, or that must not
	// run concurrently with a Delete, MUST take mu through lock(), which
	// waits for delete to end. Taking mu directly is only for read-only
	// accessors.
	mu sync.Mutex

	// deleting is non-nil while delete runs with mu released, and is closed
	// when delete ends. It is only accessed with mu held.
	deleting chan struct{}

	// checkpointRestore permits deletion to cancel a blocked restore without
	// waiting for the process mutex held by Start. Protected by mu.
	checkpointRestore *checkpointRestore
	restoreUncertain  bool

	waitBlock chan struct{}

	// pauseStateUnknown is protected by mu. A failed pause or resume may
	// have changed the runtime's freezer state before returning an error.
	pauseStateUnknown bool

	// resumeAfterExit is protected by mu. A failed exit-time thaw must be
	// retried without changing the stopped process state.
	resumeAfterExit bool

	WorkDir string

	id       string
	Bundle   string
	console  console.Console
	Platform stdio.Platform
	io       *processIO
	runtime  *runc.Runc
	// pausing preserves the pausing state.
	pausing      atomic.Bool
	status       int
	exited       time.Time
	pid          int
	closers      []io.Closer
	stdin        io.Closer
	stdio        stdio.Stdio
	Rootfs       string
	IoUID        int
	IoGID        int
	NoPivotRoot  bool
	NoNewKeyring bool
	CriuWorkPath string

	// restoreWorkPath is private to this restore. Remove it only while empty.
	restoreWorkPath      string
	ownedCheckpointInput string
}

// NewRunc returns a new runc instance for a process
func NewRunc(root, path, namespace, runtime string, systemd bool) *runc.Runc {
	if root == "" {
		root = RuncRoot
	}
	return &runc.Runc{
		Command:       runtime,
		Log:           filepath.Join(path, "log.json"),
		LogFormat:     runc.JSON,
		PdeathSignal:  unix.SIGKILL,
		Root:          filepath.Join(root, namespace),
		SystemdCgroup: systemd,
	}
}

// New returns a new process
func New(id string, runtime *runc.Runc, stdio stdio.Stdio) *Init {
	p := &Init{
		id:        id,
		runtime:   runtime,
		stdio:     stdio,
		status:    0,
		waitBlock: make(chan struct{}),
	}
	p.initState = &createdState{p: p}
	return p
}

// Create the process with the provided config
func (p *Init) Create(ctx context.Context, r *CreateConfig) (retError error) {
	var (
		err     error
		socket  *runc.Socket
		pio     *processIO
		pidFile = newPidFile(p.Bundle)
	)

	if r.Terminal {
		if socket, err = runc.NewTempConsoleSocket(); err != nil {
			return fmt.Errorf("failed to create OCI runtime console socket: %w", err)
		}
		defer socket.Close()
	} else {
		if pio, err = createIO(ctx, p.id, p.IoUID, p.IoGID, p.stdio); err != nil {
			return fmt.Errorf("failed to create init process I/O: %w", err)
		}
		p.io = pio
		defer func() {
			if retError != nil && p.io != nil {
				p.io.Close()
			}
		}()
	}
	if r.Checkpoint != "" {
		if r.OwnedCheckpoint {
			p.ownedCheckpointInput = r.Checkpoint
		}
		return p.createCheckpointedState(r, pidFile)
	}
	opts := &runc.CreateOpts{
		PidFile:      pidFile.Path(),
		NoPivot:      p.NoPivotRoot,
		NoNewKeyring: p.NoNewKeyring,
	}
	if p.io != nil {
		opts.IO = p.io.IO()
	}
	if socket != nil {
		opts.ConsoleSocket = socket
	}

	if err := podoperation.MarkDispatched(ctx); err != nil {
		return err
	}
	if err := p.runtime.Create(ctx, r.ID, r.Bundle, opts); err != nil {
		return p.runtimeError(err, "OCI runtime create failed")
	}
	if r.Stdin != "" {
		if err := p.openStdin(r.Stdin); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if socket != nil {
		console, err := socket.ReceiveMaster()
		if err != nil {
			return fmt.Errorf("failed to retrieve console master: %w", err)
		}
		console, err = p.Platform.CopyConsole(ctx, console, p.id, r.Stdin, r.Stdout, r.Stderr, &p.wg)
		if err != nil {
			return fmt.Errorf("failed to start console copy: %w", err)
		}
		p.console = console
	} else {
		if err := pio.Copy(ctx, &p.wg); err != nil {
			return fmt.Errorf("failed to start io pipe copy: %w", err)
		}
	}
	pid, err := pidFile.Read()
	if err != nil {
		return fmt.Errorf("failed to retrieve OCI runtime container pid: %w", err)
	}
	p.pid = pid
	return nil
}

func (p *Init) openStdin(path string) error {
	sc, err := fifo.OpenFifo(context.Background(), path, unix.O_WRONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return fmt.Errorf("failed to open stdin fifo %s: %w", path, err)
	}
	p.stdin = sc
	p.closers = append(p.closers, sc)
	return nil
}

func (p *Init) createCheckpointedState(r *CreateConfig, pidFile *pidFile) error {
	spec, err := oci.ReadSpec(filepath.Join(p.Bundle, oci.ConfigFilename))
	if err != nil {
		return fmt.Errorf("failed to read OCI spec for restore: %w", err)
	}

	opts := &runc.RestoreOpts{
		CheckpointOpts: runc.CheckpointOpts{
			ImagePath:  r.Checkpoint,
			WorkDir:    p.CriuWorkPath,
			ParentPath: r.ParentCheckpoint,
			// Restore locks captured by the container checkpoint operation.
			FileLocks: true,
		},
		PidFile:     pidFile.Path(),
		NoPivot:     p.NoPivotRoot,
		Detach:      true,
		NoSubreaper: true,
	}
	if err := prepareCheckpointRestore(opts, spec, label.Relabel); err != nil {
		return err
	}
	if opts.WorkDir != p.CriuWorkPath {
		p.restoreWorkPath = opts.WorkDir
	}

	if p.io != nil {
		opts.IO = p.io.IO()
	}

	p.initState = &createdCheckpointState{
		p:    p,
		opts: opts,
	}
	return nil
}

func prepareCheckpointRestore(opts *runc.RestoreOpts, spec *specs.Spec, relabel func(string, string, bool) error) error {
	if spec.Process != nil && spec.Process.SelinuxLabel != "" {
		opts.ExtraArgs = append(opts.ExtraArgs, "--lsm-profile=selinux:"+spec.Process.SelinuxLabel)
	}
	if spec.Linux == nil || spec.Linux.MountLabel == "" {
		return nil
	}

	mountLabel := spec.Linux.MountLabel
	opts.ExtraArgs = append(opts.ExtraArgs, "--lsm-mount-context="+mountLabel)
	if err := os.Mkdir(opts.WorkDir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("failed to create CRIU work directory: %w", err)
	}
	workDir, err := os.MkdirTemp(opts.WorkDir, "criu-restore-")
	if err != nil {
		return fmt.Errorf("failed to create private CRIU restore work directory: %w", err)
	}
	// Restored processes write through CRIU's inherited log fd after changing
	// their label. Do not relabel a configured work path shared by other tasks.
	if err := relabel(workDir, mountLabel, false); err != nil {
		return errors.Join(fmt.Errorf("failed to relabel CRIU restore work directory: %w", err), os.Remove(workDir))
	}
	opts.WorkDir = workDir
	return nil
}

// Wait for the process to exit
func (p *Init) Wait(ctx context.Context) error {
	select {
	case <-p.waitBlock:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ID of the process
func (p *Init) ID() string {
	return p.id
}

// Pid of the process
func (p *Init) Pid() int {
	return p.pid
}

// ExitStatus of the process
func (p *Init) ExitStatus() int {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.status
}

// ExitedAt at time when the process exited
func (p *Init) ExitedAt() time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.exited
}

// Status of the process
func (p *Init) Status(ctx context.Context) (string, error) {
	if p.pausing.Load() {
		return "pausing", nil
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	// Delete releases mu during cleanup. Keep Status readable then without
	// issuing a resume or reconciling state alongside the delete operation.
	if p.deleting != nil {
		return p.initState.Status(ctx)
	}
	if err := p.resumeExited(ctx); err != nil {
		log.G(ctx).WithError(err).Debug("resuming exited container")
	}
	if err := p.reconcilePauseState(ctx); err != nil {
		return "", err
	}
	return p.initState.Status(ctx)
}

func (p *Init) reconcilePauseState(ctx context.Context) error {
	if !p.pauseStateUnknown {
		return nil
	}

	state, err := p.runtime.State(ctx, p.id)
	if err != nil {
		return p.runtimeError(err, "failed to reconcile task pause state")
	}

	switch state.Status {
	case "running":
		p.initState = &runningState{p: p}
	case "paused":
		p.initState = &pausedState{p: p}
	default:
		// "pausing" means the freezer is still changing state, and "stopped"
		// means the process exited before SetExited ran. Do not dispatch
		// operations through the stale shim state; keep reconciling until
		// the state is known.
		return fmt.Errorf("cannot reconcile task pause state from OCI runtime status %q", state.Status)
	}
	p.pauseStateUnknown = false
	return nil
}

// Start the init process
func (p *Init) Start(ctx context.Context) error {
	p.lock()
	defer p.mu.Unlock()

	return p.initState.Start(ctx)
}

func (p *Init) start(ctx context.Context) error {
	if err := podoperation.MarkDispatched(ctx); err != nil {
		return err
	}
	err := p.runtime.Start(ctx, p.id)
	return p.runtimeError(err, "OCI runtime start failed")
}

// SetExited of the init process with the next status
func (p *Init) SetExited(status int) {
	p.lock()
	defer p.mu.Unlock()

	switch p.initState.(type) {
	case *pausedState:
		p.resumeAfterExit = true
	case *runningState:
		// A failed pause may have frozen the cgroup without changing the
		// shim state. Thaw it so other processes in the cgroup can exit.
		p.resumeAfterExit = p.pauseStateUnknown
	}
	p.pauseStateUnknown = false
	p.initState.SetExited(status)
	if err := p.resumeExited(context.Background()); err != nil {
		log.L.WithError(err).Error("resuming exited container")
	}
}

func (p *Init) resumeExited(ctx context.Context) error {
	if !p.resumeAfterExit {
		return nil
	}
	if err := p.runtime.Resume(ctx, p.id); err != nil {
		return p.runtimeError(err, "OCI runtime resume after exit failed")
	}
	p.resumeAfterExit = false
	return nil
}

func (p *Init) setExited(status int) {
	p.exited = time.Now()
	p.status = status
	p.Platform.ShutdownConsole(context.Background(), p.console)
	close(p.waitBlock)
}

// Delete the init process
func (p *Init) Delete(ctx context.Context) error {
	if err := p.cancelCheckpointRestore(ctx); err != nil {
		return err
	}
	p.lock()
	defer p.mu.Unlock()
	if p.restoreUncertain {
		return fmt.Errorf("checkpoint restore backend completion is unconfirmed: %w", errdefs.ErrFailedPrecondition)
	}
	if p.Bundle != "" {
		if _, err := os.Stat(p.restorePendingPath()); err == nil {
			return fmt.Errorf("checkpoint restore recovery remains pending: %w", errdefs.ErrFailedPrecondition)
		} else if !os.IsNotExist(err) {
			return err
		}
	}

	if err := p.resumeExited(ctx); err != nil {
		log.G(ctx).WithError(err).Debug("resuming exited container before deletion")
	}
	// Let deletion proceed even if thawing failed: the runtime may already
	// have removed the container. Retain the retry if deletion also fails.
	if err := p.initState.Delete(ctx); err != nil {
		return err
	}
	p.resumeAfterExit = false
	return nil
}

// lock acquires mu, waiting for deletion or checkpoint restore with mu released.
// It returns with mu held and deleting nil. Release with p.mu.Unlock.
func (p *Init) lock() {
	p.mu.Lock()
	for {
		wait := p.deleting
		if wait == nil && p.checkpointRestore != nil {
			wait = p.checkpointRestore.done
		}
		if wait == nil {
			return
		}
		p.mu.Unlock()
		<-wait
		p.mu.Lock()
	}
}

// cancelCheckpointRestore waits only for the runc command owned by this shim.
// Its completion does not prove that CRIU descendants or their resources have
// been removed; the caller must still perform runtime teardown.
func (p *Init) cancelCheckpointRestore(ctx context.Context) error {
	p.mu.Lock()
	restore := p.checkpointRestore
	if restore == nil {
		p.mu.Unlock()
		return nil
	}
	restore.cancel()
	p.mu.Unlock()
	select {
	case <-restore.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// restoreCheckpoint is called with mu held and returns with it held. Keep
// state mutation serialized, while allowing Delete to reach cancellation.
func (p *Init) restoreCheckpoint(ctx context.Context, opts *runc.RestoreOpts) (retErr error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, operationOwned, err := podoperation.FromContext(ctx)
	if err != nil {
		return err
	}
	if operationOwned {
		ctx = context.WithoutCancel(ctx)
	}
	// A shim crash or canceled runc command can leave CRIU work alive. Persist
	// that possibility before dispatch, and retain it when completion is unknown.
	if err := p.writeRestorePending(ctx); err != nil {
		return err
	}
	restoreCtx, cancel := context.WithCancel(ctx)
	nativeCancel := cancel
	if operationOwned {
		// An operation fence joins native completion. Killing only runc here
		// would orphan the CRIU worker that it is responsible for joining.
		nativeCancel = func() {}
	}
	restore := &checkpointRestore{cancel: nativeCancel, done: make(chan struct{})}
	p.checkpointRestore = restore
	completed := false
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.checkpointRestore = nil
		if !completed || restoreCtx.Err() != nil || (operationOwned && retErr != nil) {
			p.restoreUncertain = true
			retErr = errors.Join(retErr, restoreCtx.Err())
		} else if err := p.clearRestorePending(); err != nil {
			p.restoreUncertain = true
			retErr = errors.Join(retErr, err)
		}
		if completed && retErr == nil && p.ownedCheckpointInput != "" {
			if err := os.RemoveAll(p.ownedCheckpointInput); err != nil {
				log.G(ctx).WithError(err).Warn("retaining completed restore input for cleanup")
			} else {
				p.ownedCheckpointInput = ""
			}
		}
		close(restore.done)
		cancel()
	}()
	if err := podoperation.MarkDispatched(restoreCtx); err != nil {
		return err
	}
	_, retErr = p.runtime.Restore(restoreCtx, p.id, p.Bundle, opts)
	completed = true
	return retErr
}

func (p *Init) restorePendingPath() string { return filepath.Join(p.Bundle, "restore.pending") }

func (p *Init) writeRestorePending(ctx context.Context) error {
	if p.Bundle == "" {
		return errors.New("checkpoint restore requires a bundle directory")
	}
	f, err := os.OpenFile(p.restorePendingPath(), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return fmt.Errorf("cannot record checkpoint restore dispatch: %w", err)
	}
	operation, present, metadataErr := podoperation.FromContext(ctx)
	if metadataErr != nil {
		_ = f.Close()
		return metadataErr
	}
	marker := struct {
		ContainerID     string                  `json:"containerID"`
		CheckpointInput string                  `json:"checkpointInput,omitempty"`
		Operation       *podoperation.Operation `json:"operation,omitempty"`
	}{ContainerID: p.id, CheckpointInput: p.ownedCheckpointInput}
	if present {
		marker.Operation = &operation
	}
	if err = json.NewEncoder(f).Encode(marker); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	dir, err := os.Open(p.Bundle)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func (p *Init) clearRestorePending() error {
	if err := os.Remove(p.restorePendingPath()); err != nil {
		return err
	}
	dir, err := os.Open(p.Bundle)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

// delete is called with mu held, through lock, and returns with mu held and
// deleting cleared. It releases mu for the rest of its body, which can take
// tens of seconds (stdio drain, runc delete, rootfs umount). Methods that take
// mu through lock wait for it, so it is still exclusive with all of them.
func (p *Init) delete(ctx context.Context) error {
	done := make(chan struct{})
	p.deleting = done
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.deleting = nil
		close(done)
	}()
	shutdownAndDrain(ctx, p.Platform, p.console, &p.wg, "init process "+p.id)
	err := p.runtime.Delete(ctx, p.id, nil)
	// ignore errors if a runtime has already deleted the process
	// but we still hold metadata and pipes
	//
	// this is common during a checkpoint, runc will delete the container state
	// after a checkpoint and the container will no longer exist within runc
	if err != nil {
		if strings.Contains(err.Error(), "does not exist") {
			err = nil
		} else {
			err = p.runtimeError(err, "failed to delete task")
		}
	}
	closeIO(p.closers, p.console, p.io)
	if err2 := mount.UnmountRecursive(p.Rootfs, 0); err2 != nil {
		log.G(ctx).WithError(err2).Warn("failed to cleanup rootfs mount")
		if err == nil {
			err = fmt.Errorf("failed rootfs umount: %w", err2)
		}
	}
	if err == nil && p.restoreWorkPath != "" {
		// A task removed before restore has no log to retain. Never remove logs
		// from a restore attempt or files in the configured parent directory.
		if err2 := os.Remove(p.restoreWorkPath); err2 != nil && !errors.Is(err2, os.ErrNotExist) && !errors.Is(err2, unix.ENOTEMPTY) {
			err = fmt.Errorf("failed to remove empty CRIU restore work directory: %w", err2)
		}
	}
	if err == nil && p.ownedCheckpointInput != "" {
		if removeErr := os.RemoveAll(p.ownedCheckpointInput); removeErr != nil {
			err = fmt.Errorf("remove owned restore input: %w", removeErr)
		} else {
			p.ownedCheckpointInput = ""
		}
	}
	return err
}

// Resize the init processes console
func (p *Init) Resize(ws console.WinSize) error {
	p.lock()
	defer p.mu.Unlock()

	if p.console == nil {
		return nil
	}
	return p.console.Resize(ws)
}

// Pause the init process and all its child processes
func (p *Init) Pause(ctx context.Context) error {
	p.lock()
	defer p.mu.Unlock()

	if err := p.reconcilePauseState(ctx); err != nil {
		return err
	}
	return p.initState.Pause(ctx)
}

// Resume the init process and all its child processes
func (p *Init) Resume(ctx context.Context) error {
	p.lock()
	defer p.mu.Unlock()

	if err := p.reconcilePauseState(ctx); err != nil {
		return err
	}
	return p.initState.Resume(ctx)
}

// Kill the init process
func (p *Init) Kill(ctx context.Context, signal uint32, all bool) error {
	p.lock()
	defer p.mu.Unlock()

	return p.initState.Kill(ctx, signal, all)
}

func (p *Init) kill(ctx context.Context, signal uint32, all bool) error {
	err := p.runtime.Kill(ctx, p.id, int(signal), &runc.KillOpts{
		All: all,
	})
	return checkKillError(err)
}

// KillAll processes belonging to the init process
func (p *Init) KillAll(ctx context.Context) error {
	p.lock()
	defer p.mu.Unlock()

	err := p.runtime.Kill(ctx, p.id, int(unix.SIGKILL), &runc.KillOpts{
		All: true,
	})
	return p.runtimeError(err, "OCI runtime killall failed")
}

// Stdin of the process
func (p *Init) Stdin() io.Closer {
	return p.stdin
}

// Runtime returns the OCI runtime configured for the init process
func (p *Init) Runtime() *runc.Runc {
	return p.runtime
}

// Exec returns a new child process
func (p *Init) Exec(ctx context.Context, path string, r *ExecConfig) (Process, error) {
	p.lock()
	defer p.mu.Unlock()

	if err := p.reconcilePauseState(ctx); err != nil {
		return nil, err
	}
	return p.initState.Exec(ctx, path, r)
}

// exec returns a new exec'd process
func (p *Init) exec(ctx context.Context, path string, r *ExecConfig) (Process, error) {
	// process exec request
	var spec specs.Process
	if err := json.Unmarshal(r.Spec.Value, &spec); err != nil {
		return nil, err
	}
	spec.Terminal = r.Terminal

	e := &execProcess{
		id:     r.ID,
		path:   path,
		parent: p,
		spec:   spec,
		stdio: stdio.Stdio{
			Stdin:    r.Stdin,
			Stdout:   r.Stdout,
			Stderr:   r.Stderr,
			Terminal: r.Terminal,
		},
		waitBlock: make(chan struct{}),
	}
	e.execState = &execCreatedState{p: e}
	return e, nil
}

// Checkpoint the init process
func (p *Init) Checkpoint(ctx context.Context, r *CheckpointConfig) error {
	p.lock()
	defer p.mu.Unlock()

	if err := p.reconcilePauseState(ctx); err != nil {
		return err
	}
	return p.initState.Checkpoint(ctx, r)
}

func (p *Init) checkpoint(ctx context.Context, r *CheckpointConfig) error {
	_, operationOwned, metadataErr := podoperation.FromContext(ctx)
	if metadataErr != nil {
		return metadataErr
	}
	if operationOwned && (!filepath.IsAbs(r.WorkDir) || !filepath.IsAbs(r.Path)) {
		return fmt.Errorf("pod checkpoint requires absolute image and work directories: %w", errdefs.ErrInvalidArgument)
	}
	var actions []runc.CheckpointAction
	if !r.Exit {
		actions = append(actions, runc.LeaveRunning)
	}
	// keep criu work directory if criu work dir is set
	work := r.WorkDir
	if work == "" {
		work = filepath.Join(p.WorkDir, "criu-work")
		defer os.RemoveAll(work)
	}
	if err := podoperation.MarkDispatched(ctx); err != nil {
		return err
	}
	if err := p.runtime.Checkpoint(ctx, p.id, &runc.CheckpointOpts{
		WorkDir:                  work,
		ImagePath:                r.Path,
		AllowOpenTCP:             r.AllowOpenTCP,
		AllowExternalUnixSockets: r.AllowExternalUnixSockets,
		AllowTerminal:            r.AllowTerminal,
		FileLocks:                r.FileLocks,
		EmptyNamespaces:          r.EmptyNamespaces,
		ParentPath:               r.ParentPath,
	}, actions...); err != nil {
		if operationOwned && !r.Exit && checkpointCommandExited(p.runtime.Command, err) {
			// The foreground dump has returned. Cancellation can now resume
			// the source and discard partial images in the owned directory.
			podoperation.MarkSettled(ctx)
		}
		dumpLog := filepath.Join(work, "dump.log")
		// Pod checkpoint scratch belongs to the caller's bounded filesystem.
		// Copying an ENOSPC diagnostic into the bundle would escape that limit.
		if !operationOwned {
			dumpLog = filepath.Join(p.Bundle, "criu-dump.log")
			if cerr := copyFile(dumpLog, filepath.Join(work, "dump.log")); cerr != nil {
				log.G(ctx).WithError(cerr).Error("failed to copy dump.log to criu-dump.log")
			}
		}
		return fmt.Errorf("%s path= %s", criuError(err), dumpLog)
	}
	return nil
}

// A signal can leave CRIU using the checkpoint directory after runc exits.
// The shim reaper reports signals as 128 + signal.
func checkpointCommandExited(command string, err error) bool {
	if exit, ok := errors.AsType[*runc.ExitError](err); ok {
		return exit.Status > 0 && exit.Status < 128
	}

	// go-runc v1.2.1 formats the exit error together with captured output.
	// Read only the monitor's diagnostic, never the command's output.
	if command == "" {
		command = runc.DefaultCommand
	}
	status, ok := strings.CutPrefix(err.Error(), command+" did not terminate successfully: exit status ")
	if !ok {
		return false
	}
	status, _, ok = strings.Cut(status, ": ")
	if !ok {
		return false
	}
	code, parseErr := strconv.ParseUint(status, 10, 7)
	return parseErr == nil && code > 0 && status == strconv.FormatUint(code, 10)
}

// Update the processes resource configuration
func (p *Init) Update(ctx context.Context, r *google_protobuf.Any) error {
	p.lock()
	defer p.mu.Unlock()

	return p.initState.Update(ctx, r)
}

func (p *Init) update(ctx context.Context, r *google_protobuf.Any) error {
	var resources specs.LinuxResources
	if err := json.Unmarshal(r.Value, &resources); err != nil {
		return err
	}
	if err := podoperation.MarkDispatched(ctx); err != nil {
		return err
	}
	return p.runtime.Update(ctx, p.id, &resources)
}

// Stdio of the process
func (p *Init) Stdio() stdio.Stdio {
	return p.stdio
}

func (p *Init) runtimeError(rErr error, msg string) error {
	if rErr == nil {
		return nil
	}

	rMsg, err := LastRuntimeError(p.runtime)
	switch {
	case err != nil:
		return fmt.Errorf("%s: %s (%s): %w", msg, "unable to retrieve OCI runtime error", err.Error(), rErr)
	case rMsg == "":
		return fmt.Errorf("%s: %w", msg, rErr)
	default:
		return fmt.Errorf("%s: %s", msg, rMsg)
	}
}

func withConditionalIO(c stdio.Stdio) runc.IOOpt {
	return func(o *runc.IOOption) {
		o.OpenStdin = c.Stdin != ""
		o.OpenStdout = c.Stdout != ""
		o.OpenStderr = c.Stderr != ""
	}
}
