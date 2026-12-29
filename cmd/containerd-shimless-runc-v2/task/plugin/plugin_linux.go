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

package plugin

import (
	"context"
	_ "embed"
	"fmt"

	"github.com/containerd/plugin"
	"github.com/containerd/plugin/registry"

	"github.com/containerd/containerd/v2/cmd/containerd-shimless-runc-v2/config"
	"github.com/containerd/containerd/v2/cmd/containerd-shimless-runc-v2/task"
	"github.com/containerd/containerd/v2/core/events"
	v2 "github.com/containerd/containerd/v2/core/runtime/v2"
	"github.com/containerd/containerd/v2/internal/cri/constants"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/pkg/shim"
	"github.com/containerd/containerd/v2/pkg/shutdown"
	"github.com/containerd/containerd/v2/plugins"
)

// LocalPublisher provides a no-op implementation of event publisher Close method
type LocalPublisher struct {
	events.Publisher
}

// Close implements a no-op closer for local event publishing
func (l *LocalPublisher) Close() error {
	return nil
}

func init() {
	registry.Register(&plugin.Registration{
		Type: plugins.ShimLessPlugin,
		ID:   config.Protocol,
		Requires: []plugin.Type{
			plugins.EventPlugin,
			plugins.InternalPlugin,
		},
		InitFn: func(ic *plugin.InitContext) (any, error) {
			p, err := getPublish(ic)
			if err != nil {
				return nil, err
			}
			ctx := ic.Context
			ns, _ := namespaces.Namespace(ctx)
			if ns == "" {
				ns = constants.K8sContainerdNamespace
			}
			ctx = namespaces.WithNamespace(ctx, ns)
			_, ss := shutdown.WithShutdown(context.Background())

			taskService, err := task.NewTaskService(ctx, p, ss)
			if err == nil {
				v2.RegisterShimPlugin(config.Protocol, taskService)
			}
			return taskService, err
		},
	})

}

func getPublish(ic *plugin.InitContext) (shim.Publisher, error) {
	pp, err := ic.GetByID(plugins.EventPlugin, "exchange")
	if err == nil {
		publisher, ok := pp.(events.Publisher)
		if !ok {
			return nil, fmt.Errorf("event plugin exchange has unexpected type %T", pp)
		}
		p := &LocalPublisher{Publisher: publisher}
		return p, nil
	}
	pp, err = ic.GetByID(plugins.EventPlugin, "publisher")
	if err == nil {
		return pp.(shim.Publisher), nil
	}
	return nil, err
}
