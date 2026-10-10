// Package manager implements container runtime management for shimless runc
package manager

import (
	"context"
	"io"

	"github.com/containerd/containerd/api/types"
	"github.com/containerd/containerd/v2/cmd/containerd-shimless-runc-v2/config"
	"github.com/containerd/containerd/v2/pkg/shim"
)

type shimlessManager struct {
	inner shim.Manager
}

// NewShimlessManager create a new shimless manager
func NewShimlessManager(name string) shim.Manager {
	return &shimlessManager{
		inner: NewShimManager(name),
	}
}

func (m shimlessManager) Name() string {
	return m.inner.Name()
}

func (m shimlessManager) Start(ctx context.Context, id string, opts shim.StartOpts) (shim.BootstrapParams, error) {
	var params shim.BootstrapParams
	params.Version = 3
	params.Protocol = "shimless"
	params.Address = config.ShimAddress
	return params, nil
}

func (m shimlessManager) Stop(ctx context.Context, id string) (shim.StopStatus, error) {
	return m.inner.Stop(ctx, id)
}

func (m shimlessManager) Info(ctx context.Context, optionsR io.Reader) (*types.RuntimeInfo, error) {
	return m.inner.Info(ctx, optionsR)
}
