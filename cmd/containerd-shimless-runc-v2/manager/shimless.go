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
	inner shim.Manager //nolint:staticcheck // legacy shim manager API used by shimless runtime
}

// NewShimlessManager create a new shimless manager
func NewShimlessManager(name string) shim.Manager { //nolint:staticcheck // legacy shim manager API used by shimless runtime
	return &shimlessManager{
		inner: NewShimManager(name),
	}
}

func (m shimlessManager) Name() string {
	return m.inner.Name()
}

func (m shimlessManager) Start(ctx context.Context, id string, opts shim.StartOpts) (shim.BootstrapParams, error) { //nolint:staticcheck // legacy shim manager API used by shimless runtime
	var params shim.BootstrapParams //nolint:staticcheck // legacy shim manager API used by shimless runtime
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
