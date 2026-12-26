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

package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	gorunc "github.com/containerd/go-runc"
	"github.com/moby/sys/mountinfo"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"golang.org/x/sys/unix"

	"github.com/containerd/containerd/api/types"
	"github.com/containerd/containerd/v2/cmd/containerd-shim-runc-v2/process"
	"github.com/containerd/containerd/v2/cmd/containerd-shim-runc-v2/runc"
	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/internal/cri/sandboxfiles"
	"github.com/containerd/containerd/v2/pkg/namespaces"
)

// Everything the sandbox creates lives at fixed paths (see the package doc),
// under the shim bundle except for the rootfs of the setup runc container
// (see rootfsPath):
//
//	<bundle>/ns/{ipc,uts}   namespace pins, ns/pid for a shared-PID pod and
//	                        ns/user for a user namespaced pod
//	<bundle>/hostname       the pod hostname
//	<bundle>/hosts          a copy of the host /etc/hosts
//	<bundle>/resolv.conf    the pod DNS configuration
//	<bundle>/shm            the pod /dev/shm tmpfs
//	<bundle>/runc           the bundle of the setup runc container: its
//	                        config.json, init.pid and runc log

// setupFiles creates the pod shared files and returns the mounts that expose
// them to the containers of the pod; CRI picks the sources up from the
// sandbox attachments. The files are created through an os.Root of the
// bundle, which does not follow a symlink out of it.
func setupFiles(bundle string, cfg *Config) ([]*types.Mount, error) {
	root, err := os.OpenRoot(bundle)
	if err != nil {
		return nil, fmt.Errorf("failed to open the bundle: %w", err)
	}
	defer root.Close()

	var mounts []*types.Mount
	bind := func(destination, source string) {
		mounts = append(mounts, &types.Mount{Type: "bind", Source: source, Target: destination})
	}

	hostname := filepath.Join(bundle, sandboxfiles.HostnameFile)
	if err := root.WriteFile(sandboxfiles.HostnameFile, sandboxfiles.HostnameContent(cfg.Hostname), 0o644); err != nil {
		return nil, fmt.Errorf("failed to write %s: %w", hostname, err)
	}
	bind(sandboxfiles.EtcHostname, hostname)

	hosts := filepath.Join(bundle, sandboxfiles.HostsFile)
	if err := copyFile(root, sandboxfiles.EtcHosts, sandboxfiles.HostsFile); err != nil {
		return nil, fmt.Errorf("failed to create %s: %w", hosts, err)
	}
	bind(sandboxfiles.EtcHosts, hosts)

	resolvConf := filepath.Join(bundle, sandboxfiles.ResolvConfFile)
	if cfg.DNS != nil {
		content := sandboxfiles.ResolvConfContent(cfg.DNS.GetServers(), cfg.DNS.GetSearches(), cfg.DNS.GetOptions())
		if err := root.WriteFile(sandboxfiles.ResolvConfFile, content, 0o644); err != nil {
			return nil, fmt.Errorf("failed to write %s: %w", resolvConf, err)
		}
	} else {
		// No DNS config means the host resolver configuration, as for pause.
		if err := copyFile(root, sandboxfiles.ResolvConfPath, sandboxfiles.ResolvConfFile); err != nil {
			return nil, fmt.Errorf("failed to create %s: %w", resolvConf, err)
		}
	}
	bind(sandboxfiles.ResolvConfPath, resolvConf)

	if !cfg.HostIPC {
		shm := filepath.Join(bundle, sandboxfiles.ShmDir)
		// The tmpfs is mounted by path, so the directory must be one that
		// this call creates, and not a symlink that is already there.
		if err := root.Mkdir(sandboxfiles.ShmDir, 0o700); err != nil {
			return nil, fmt.Errorf("failed to create %s: %w", shm, err)
		}
		if err := unix.Mount("shm", shm, "tmpfs", unix.MS_NOEXEC|unix.MS_NOSUID|unix.MS_NODEV, sandboxfiles.ShmMountData(cfg.ShmSize)); err != nil {
			return nil, fmt.Errorf("failed to mount the pod shm at %s: %w", shm, err)
		}
		bind(sandboxfiles.DevShm, shm)
	}
	return mounts, nil
}

// copyFile copies the host file src to name in root.
func copyFile(root *os.Root, src, name string) error {
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return root.WriteFile(name, b, 0o644)
}

// Delete cleans up a sandbox bundle during "shim delete". If the setup runc
// container bundle still exists, it force-deletes the container before calling
// Cleanup.
func Delete(ctx context.Context, bundle, id string) error {
	root, err := os.OpenRoot(bundle)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return os.RemoveAll(rootfsPath(bundle))
		}
		return fmt.Errorf("failed to open the bundle: %w", err)
	}
	fi, err := root.Lstat(runcDir)
	root.Close()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("failed to check %s: %w", runcDir, err)
	}
	if err == nil && fi.IsDir() {
		ns, err := namespaces.NamespaceRequired(ctx)
		if err != nil {
			return err
		}
		opts, err := runc.ReadOptions(bundle)
		if err != nil {
			return fmt.Errorf("failed to read the runc options: %w", err)
		}
		r := process.NewRunc(opts.GetRoot(), filepath.Join(bundle, runcDir), ns, opts.GetBinaryName(), opts.GetSystemdCgroup())
		if err := r.Delete(ctx, id, &gorunc.DeleteOpts{Force: true}); err != nil {
			return fmt.Errorf("failed to remove sandbox runc container: %w", err)
		}
	}
	return Cleanup(ctx, bundle)
}

// Cleanup removes everything the sandbox shim created under bundle: it
// unmounts the mounts at their fixed paths (the namespace pins and the shm
// tmpfs) and removes the pin, container and shared files. A mount that is
// still in use fails the cleanup, and the caller retries it; a detached mount
// would leak.
// It is idempotent and does not rely on any state, so it serves create
// failure, StopSandbox and "shim delete" alike; a mount left behind would
// keep containerd from deleting the bundle. initProcess.stop, or Delete during
// "shim delete", deletes the setup runc container through runc.
func Cleanup(ctx context.Context, bundle string) error {
	root, err := os.OpenRoot(bundle)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("failed to open the bundle: %w", err)
		}
		// A bundle that does not exist does not have anything to unmount
		// or remove.
		return os.RemoveAll(rootfsPath(bundle))
	}
	defer root.Close()

	var errs []error
	for _, name := range []string{
		filepath.Join(pinDir, string(specs.IPCNamespace)),
		filepath.Join(pinDir, string(specs.UTSNamespace)),
		filepath.Join(pinDir, string(specs.PIDNamespace)),
		filepath.Join(pinDir, string(specs.UserNamespace)),
		sandboxfiles.ShmDir,
	} {
		// The unmount takes a path and follows a symlink. A symlink is not
		// a mount of the sandbox.
		fi, err := root.Lstat(name)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, fmt.Errorf("failed to check %s: %w", name, err))
			}
			continue
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			continue
		}
		p := filepath.Join(bundle, name)
		// Only a mount point is unmounted: umount(2) on a plain file needs
		// the same privilege as on a mount, and answers EPERM before EINVAL.
		mounted, err := mountinfo.Mounted(p)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, fmt.Errorf("failed to check %s: %w", p, err))
			}
			continue
		}
		if !mounted {
			continue
		}
		if err := mount.UnmountAll(p, 0); err != nil {
			errs = append(errs, fmt.Errorf("failed to unmount %s: %w", p, err))
		}
	}
	if len(errs) > 0 {
		// Nothing is removed while one of the mounts is still in place.
		return errors.Join(errs...)
	}
	for _, name := range []string{pinDir, runcDir, sandboxfiles.ShmDir, sandboxfiles.HostnameFile, sandboxfiles.HostsFile, sandboxfiles.ResolvConfFile} {
		if err := root.RemoveAll(name); err != nil {
			errs = append(errs, fmt.Errorf("failed to remove %s: %w", name, err))
		}
	}
	if err := os.RemoveAll(rootfsPath(bundle)); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}
