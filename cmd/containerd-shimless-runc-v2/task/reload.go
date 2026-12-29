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

package task

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/containerd/log"
	"github.com/containerd/typeurl/v2"

	eventstypes "github.com/containerd/containerd/api/events"
	"github.com/containerd/containerd/api/types/runc/options"
	"github.com/containerd/containerd/v2/cmd/containerd-shimless-runc-v2/process"
	"github.com/containerd/containerd/v2/cmd/containerd-shimless-runc-v2/runc"
	"github.com/containerd/containerd/v2/cmd/containerd-shimless-runc-v2/watch"
	v2 "github.com/containerd/containerd/v2/core/runtime/v2"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/pkg/protobuf"
)

func (s *service) reloadExistingContainers(ctx context.Context) error {
	nsDirs, err := os.ReadDir(s.stateDir)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	for _, nsd := range nsDirs {
		if !nsd.IsDir() {
			continue
		}

		ns := nsd.Name()
		if len(ns) > 0 && ns[0] == '.' {
			continue
		}

		log.G(ctx).WithField("namespace", ns).Info("xxxxxxxx loading tasks in namespace")
		if err := s.loadContainers(namespaces.WithNamespace(ctx, ns)); err != nil {
			log.G(ctx).WithField("namespace", ns).WithError(err).Error("xxxxxxxx loading tasks in namespace")
			continue
		}
	}
	s.monitor.FinishInit()
	return nil
}

func (s *service) loadContainers(ctx context.Context) error {
	ns, err := namespaces.NamespaceRequired(ctx)
	if err != nil {
		return err
	}
	ctx = log.WithLogger(ctx, log.G(ctx).WithField("namespace", ns))

	shimDirs, err := os.ReadDir(filepath.Join(s.stateDir, ns))
	if err != nil {
		return err
	}

	for _, sd := range shimDirs {
		if !sd.IsDir() {
			continue
		}

		id := sd.Name()
		if len(id) > 0 && id[0] == '.' {
			continue
		}
		bundle, err := v2.LoadBundle(ctx, s.stateDir, id) //nolint:staticcheck // legacy shim reload path
		if err != nil {
			// it is a programmer error if the context does not have a namespace
			return err
		}
		// fast path
		isEmpty, err := isDirEmpty(bundle.Path)
		if err != nil {
			bundle.Delete()
			log.G(ctx).WithError(err).Errorf("fast path read bundle path for %s", bundle.Path)
			continue
		}
		if isEmpty {
			bundle.Delete()
			continue
		}
		if err := s.loadContainer(ctx, id); err != nil {
			log.G(ctx).WithError(err).WithField("namespace", ns).WithField("id", id).Error("xxxxxxxx loading tasks err")
			bundle.Delete()
			continue
		}
	}
	return nil
}

func (s *service) loadContainer(ctx context.Context, id string) error {
	ns, err := namespaces.NamespaceRequired(ctx)
	if err != nil {
		return err
	}
	bundle := filepath.Join(s.stateDir, ns, id)
	eventID, err := watch.ReadTraceEventID(bundle)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	log.G(ctx).WithField("id", id).Info("xxxxxxxx loading tasks")
	r, err := runc.ReadInitReq(bundle)
	if err != nil {
		return err
	}
	opts := &options.Options{}
	if r.Options.GetValue() != nil {
		if v, err := typeurl.UnmarshalAny(r.Options); err != nil {
			return err
		} else if v != nil {
			o, ok := v.(*options.Options)
			if !ok {
				return fmt.Errorf("unexpected options type %T", v)
			}
			opts = o
		}
	}
	var pmounts []process.Mount
	for _, m := range r.Rootfs {
		pmounts = append(pmounts, process.Mount{
			Options: m.Options,
			Source:  m.Source,
			Type:    m.Type,
			Target:  m.Target,
		})
	}
	rootfs := ""
	if len(r.Rootfs) > 0 {
		rootfs = filepath.Join(r.Bundle, "rootfs")
	}
	config := &process.CreateConfig{
		ID:               r.ID,
		Bundle:           r.Bundle,
		Checkpoint:       r.Checkpoint,
		ParentCheckpoint: r.ParentCheckpoint,
		Options:          r.Options,
		Runtime:          opts.BinaryName,
		Rootfs:           pmounts,
		Stdin:            r.Stdin,
		Stdout:           r.Stdout,
		Stderr:           r.Stderr,
		Terminal:         r.Terminal,
	}
	p, err := runc.NewInit(
		ctx,
		r.Bundle,
		filepath.Join(r.Bundle, "work"),
		ns,
		s.platform,
		config,
		opts,
		rootfs,
	)
	if err != nil {
		return err
	}
	p.SetTraceEventID(eventID)
	if err = p.ReInit(ctx); err != nil {
		clearInit(ctx, s, p)
		return err
	}
	if err = s.monitor.ReTrace(p); err != nil {
		clearInit(ctx, s, p)
		return err
	}
	container := runc.CreateContainer(r, p)
	s.containers[r.ID] = container
	s.initState(container, p)
	return nil
}

func (s *service) initState(container *runc.Container, p *process.Init) {
	started, cleanup := s.preStart(nil)
	started(container, p)
	cleanup()
	started, cleanup = s.preStart(container)
	started(container, p)
	cleanup()
}

func clearInit(ctx context.Context, s *service, p *process.Init) {
	if err := p.Delete(ctx); err != nil {
		log.G(ctx).WithError(err).Errorf("delete process %s err", p.ID())
	}
	if err := s.monitor.DeleteExitedEvent(p.TraceEventID()); err != nil {
		log.G(ctx).WithError(err).Errorf("delete process %s exit event %d err", p.ID(), p.TraceEventID())
	}
	s.send(&eventstypes.TaskExit{
		ContainerID: p.ID(),
		ID:          p.ID(),
		Pid:         uint32(p.Pid()),
		ExitStatus:  255,
		ExitedAt:    protobuf.ToTimestamp(time.Now()),
	})
	s.send(&eventstypes.TaskDelete{
		ContainerID: p.ID(),
		ID:          p.ID(),
		Pid:         uint32(p.Pid()),
		ExitStatus:  255,
		ExitedAt:    protobuf.ToTimestamp(time.Now()),
	})
}

// 判断目录是否为空
func isDirEmpty(dirPath string) (bool, error) {
	// 打开目录
	dir, err := os.Open(dirPath)
	if err != nil {
		return false, err
	}
	defer dir.Close()

	_, err = dir.Readdirnames(1)
	if err == io.EOF {
		return true, nil // 如果到达 EOF，说明目录为空
	}
	if err != nil {
		return false, err // 发生其他错误
	}

	return false, nil // 读取到了文件名，目录非空
}
