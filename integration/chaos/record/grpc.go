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

package record

import (
	"context"
	"path"
	"strconv"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/status"
	runtimeapi "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func (r *Recorder) UnaryClientInterceptor() grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		span := r.Start(ctx, "grpc", path.Base(method))
		addFields(span, req)
		err := invoker(ctx, method, req, reply, cc, opts...)
		addFields(span, reply)
		if code := status.Code(err); code != 0 {
			span.Set("grpc_code", code.String())
		}
		span.End(err)
		return err
	}
}

func addFields(span *Span, msg any) {
	if msg == nil {
		return
	}
	if id, ok := msg.(interface{ GetPodSandboxId() string }); ok {
		span.Set("sandbox_id", id.GetPodSandboxId())
	}
	if id, ok := msg.(interface{ GetContainerId() string }); ok {
		span.Set("container_id", id.GetContainerId())
	}
	switch m := msg.(type) {
	case *runtimeapi.RunPodSandboxRequest:
		if cfg := m.GetConfig(); cfg != nil {
			span.Set("pod", cfg.GetMetadata().GetName())
			for k, v := range cfg.GetAnnotations() {
				span.Set("annotation."+k, v)
			}
		}
	case *runtimeapi.CreateContainerRequest:
		span.Set("container", m.GetConfig().GetMetadata().GetName())
	case *runtimeapi.ExecSyncRequest:
		span.Set("cmd", strings.Join(m.GetCmd(), " "))
	case *runtimeapi.PullImageRequest:
		span.Set("image", m.GetImage().GetImage())
	case *runtimeapi.ListPodSandboxResponse:
		if m != nil {
			span.Set("count", strconv.Itoa(len(m.GetItems())))
		}
	case *runtimeapi.ListContainersResponse:
		if m != nil {
			span.Set("count", strconv.Itoa(len(m.GetContainers())))
		}
	case *runtimeapi.ExecSyncResponse:
		if m != nil {
			span.Set("exit_code", strconv.Itoa(int(m.GetExitCode())))
		}
	}
}
