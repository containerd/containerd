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

package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

var (
	ErrRunning    = errors.New("containerd is already running")
	ErrNotRunning = errors.New("containerd is not running")
)

const (
	defaultBinary = "containerd"
	probeInterval = 200 * time.Millisecond
	probeTimeout  = 5 * time.Second
)

type Config struct {
	Dir        string
	Binary     string
	Env        []string
	ConfigTOML []byte
}

type Daemon struct {
	dir string

	mu   sync.Mutex
	cfg  Config
	proc *process
}

func New(cfg Config) (*Daemon, error) {
	if cfg.Dir == "" {
		return nil, errors.New("daemon: Config.Dir is required")
	}
	return &Daemon{dir: cfg.Dir, cfg: cfg}, nil
}

func (d *Daemon) Address() string {
	return filepath.Join(d.dir, "containerd.sock")
}

func (d *Daemon) RootDir() string {
	return filepath.Join(d.dir, "root")
}

func (d *Daemon) StateDir() string {
	return filepath.Join(d.dir, "state")
}

func (d *Daemon) ConfigPath() string {
	return filepath.Join(d.dir, "config.toml")
}

func (d *Daemon) LogPath() string {
	return filepath.Join(d.dir, "containerd.log")
}

func (d *Daemon) Update(fn func(*Config)) {
	d.mu.Lock()
	defer d.mu.Unlock()

	fn(&d.cfg)
	d.cfg.Dir = d.dir
}

func (d *Daemon) Start() error {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.proc != nil {
		return ErrRunning
	}

	if err := os.WriteFile(d.ConfigPath(), d.cfg.ConfigTOML, 0600); err != nil {
		return fmt.Errorf("failed to write containerd config: %w", err)
	}

	logFile, err := os.OpenFile(d.LogPath(), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
	if err != nil {
		return fmt.Errorf("failed to open containerd log: %w", err)
	}
	defer logFile.Close()

	p, err := startProcess(d.command(d.cfg, logFile))
	if err != nil {
		return fmt.Errorf("failed to start containerd: %w", err)
	}
	d.proc = p
	return nil
}

func (d *Daemon) command(cfg Config, output *os.File) *exec.Cmd {
	binary := cfg.Binary
	if binary == "" {
		binary = defaultBinary
	}

	cmd := exec.Command(binary,
		"--root", d.RootDir(),
		"--state", d.StateDir(),
		"--address", d.Address(),
		"--config", d.ConfigPath(),
		"--log-level", "debug",
	)
	cmd.Env = append(os.Environ(), cfg.Env...)
	cmd.Stdout = output
	cmd.Stderr = output
	return cmd
}

func (d *Daemon) WaitReady(ctx context.Context, probe Probe) error {
	if probe == nil {
		probe = Serving
	}

	p, err := d.process()
	if err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-p.exited:
			cancel()
		case <-ctx.Done():
		}
	}()

	var lastErr error
	for ctx.Err() == nil && !p.hasExited() {
		lastErr = runProbe(ctx, probe, d.Address())
		if lastErr == nil {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(probeInterval):
		}
	}
	if p.hasExited() {
		return fmt.Errorf("containerd exited before it was ready: %s", p.exitStatus())
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("containerd is not ready: %w", errors.Join(err, lastErr))
	}
	return nil
}

func runProbe(ctx context.Context, probe Probe, address string) error {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()

	if err := probe(ctx, address); err != nil {
		return err
	}
	return ctx.Err()
}

func (d *Daemon) Signal(sig syscall.Signal) error {
	p, err := d.process()
	if err != nil {
		return err
	}
	return p.cmd.Process.Signal(sig)
}

func (d *Daemon) Wait(ctx context.Context) error {
	p, err := d.process()
	if err != nil {
		return err
	}

	select {
	case <-p.exited:
		d.release(p)
		return p.waitErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (d *Daemon) Stop(ctx context.Context) error {
	p, err := d.process()
	if err != nil {
		return err
	}
	if err := p.signal(syscall.SIGTERM); err != nil {
		return err
	}
	defer d.release(p)

	select {
	case <-p.exited:
	case <-ctx.Done():
		_ = p.cmd.Process.Kill()
		<-p.exited
		return fmt.Errorf("containerd did not exit after SIGTERM and was killed: %w", ctx.Err())
	}

	if p.waitErr != nil {
		return fmt.Errorf("containerd did not exit cleanly: %w", p.waitErr)
	}
	return nil
}

func (d *Daemon) Kill() error {
	p, err := d.process()
	if err != nil {
		return err
	}
	if err := p.signal(syscall.SIGKILL); err != nil {
		return err
	}
	defer d.release(p)

	<-p.exited
	if !p.killed() {
		return fmt.Errorf("containerd exited before SIGKILL took effect: %s", p.exitStatus())
	}
	return nil
}

func (d *Daemon) process() (*process, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.proc == nil {
		return nil, ErrNotRunning
	}
	return d.proc, nil
}

func (d *Daemon) release(p *process) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.proc == p {
		d.proc = nil
	}
}
