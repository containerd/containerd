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

package node

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	runtimeapi "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/integration/chaos/utils"
	"github.com/containerd/containerd/v2/integration/images"
	"github.com/containerd/containerd/v2/integration/internal/daemon"
)

const (
	socketRoot     = "/run"
	readyTimeout   = 30 * time.Second
	stopTimeout    = 30 * time.Second
	criCallTimeout = 10 * time.Second
	purgeRetry     = time.Second
	purgeTimeout   = 2 * time.Minute
)

type Config struct {
	Dir            string
	ShimBinary     string
	CNIPlugin      string
	PodAnnotations []string
	DialOptions    []grpc.DialOption
}

type Node struct {
	CRI     runtimeapi.RuntimeServiceClient
	Cgroups Cgroups

	id     string
	cfg    Config
	daemon *daemon.Daemon
	conn   *grpc.ClientConn
}

func New(cfg Config) (*Node, error) {
	id := fmt.Sprintf("chaos-%d", rand.Uint32())
	n := &Node{
		id:      id,
		cfg:     cfg,
		Cgroups: newCgroups("/" + id),
	}
	var err error
	if n.daemon, err = daemon.New(daemon.Config{Dir: cfg.Dir}); err != nil {
		return nil, err
	}
	dialOpts := append([]grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}, cfg.DialOptions...)
	if n.conn, err = grpc.NewClient("unix:"+n.daemon.Address(), dialOpts...); err != nil {
		return nil, err
	}
	n.CRI = runtimeapi.NewRuntimeServiceClient(n.conn)
	return n, nil
}

func (n *Node) LogPath() string {
	return n.daemon.LogPath()
}

func (n *Node) Start(ctx context.Context) error {
	if err := n.Cgroups.create(); err != nil {
		return err
	}
	if err := n.prepareConfigs(); err != nil {
		return err
	}
	if err := n.startContainerd(ctx); err != nil {
		return err
	}
	return n.pullImages(ctx)
}

func (n *Node) Purge(ctx context.Context) ([]string, error) {
	list, err := utils.WithTimeoutResult(ctx, criCallTimeout, func(ctx context.Context) (*runtimeapi.ListPodSandboxResponse, error) {
		return n.CRI.ListPodSandbox(ctx, &runtimeapi.ListPodSandboxRequest{})
	})
	if err != nil {
		return nil, err
	}
	var purged []string
	for _, sandbox := range list.Items {
		if err := utils.Retry(ctx, purgeRetry, purgeTimeout, func(ctx context.Context) error {
			return utils.WithTimeout(ctx, criCallTimeout, func(ctx context.Context) error {
				if _, err := n.CRI.StopPodSandbox(ctx, &runtimeapi.StopPodSandboxRequest{PodSandboxId: sandbox.Id}); err != nil {
					return fmt.Errorf("StopPodSandbox: %w", err)
				}
				if _, err := n.CRI.RemovePodSandbox(ctx, &runtimeapi.RemovePodSandboxRequest{PodSandboxId: sandbox.Id}); err != nil {
					return fmt.Errorf("RemovePodSandbox: %w", err)
				}
				return nil
			})
		}); err != nil {
			return purged, err
		}
		purged = append(purged, sandbox.Id)
	}
	return purged, nil
}

func (n *Node) Close() error {
	return errors.Join(
		n.stopContainerd(),
		n.conn.Close(),
		n.Cgroups.remove(),
		os.RemoveAll(n.shimSockets()),
		mount.UnmountRecursive(n.cfg.Dir, 0),
	)
}

func (n *Node) startContainerd(ctx context.Context) error {
	if err := n.daemon.Start(); err != nil {
		return err
	}
	return utils.WithTimeout(ctx, readyTimeout, func(ctx context.Context) error {
		return n.daemon.WaitReady(ctx, daemon.CRIReady)
	})
}

func (n *Node) stopContainerd() error {
	return utils.WithTimeout(context.Background(), stopTimeout, func(ctx context.Context) error {
		if err := n.daemon.Stop(ctx); !errors.Is(err, daemon.ErrNotRunning) {
			return err
		}
		return nil
	})
}

func (n *Node) pullImages(ctx context.Context) error {
	client := runtimeapi.NewImageServiceClient(n.conn)
	for _, image := range []int{images.Pause, images.BusyBox} {
		request := &runtimeapi.PullImageRequest{Image: &runtimeapi.ImageSpec{Image: images.Get(image)}}
		if _, err := client.PullImage(ctx, request); err != nil {
			return err
		}
	}
	return nil
}

func (n *Node) shimSockets() string {
	return filepath.Join(socketRoot, n.id)
}
