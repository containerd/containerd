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

	"github.com/containerd/log"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health/grpc_health_v1"
	runtimeapi "k8s.io/cri-api/pkg/apis/runtime/v1"
)

type Probe func(ctx context.Context, address string) error

func dial(address string) (*grpc.ClientConn, error) {
	return grpc.NewClient("unix:"+address,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
}

func Serving(ctx context.Context, address string) error {
	conn, err := dial(address)
	if err != nil {
		return err
	}
	defer conn.Close()

	resp, err := grpc_health_v1.NewHealthClient(conn).Check(ctx, &grpc_health_v1.HealthCheckRequest{})
	if err != nil {
		return err
	}
	if resp.Status != grpc_health_v1.HealthCheckResponse_SERVING {
		return fmt.Errorf("containerd is %s", resp.Status)
	}
	return nil
}

func CRIReady(ctx context.Context, address string) error {
	conn, err := dial(address)
	if err != nil {
		return err
	}
	defer conn.Close()

	client := runtimeapi.NewRuntimeServiceClient(conn)
	resp, err := client.Status(ctx, &runtimeapi.StatusRequest{})
	if err != nil {
		return err
	}
	var runtimeReady, networkReported bool
	for _, cond := range resp.GetStatus().GetConditions() {
		switch cond.GetType() {
		case runtimeapi.RuntimeReady:
			if !cond.GetStatus() {
				return fmt.Errorf("CRI runtime is not ready: %s: %s", cond.GetReason(), cond.GetMessage())
			}
			runtimeReady = true
		case runtimeapi.NetworkReady:
			// Tests using host networking can run while CNI is still initializing.
			networkReported = true
		}
	}
	if !runtimeReady || !networkReported {
		return errors.New("CRI status is missing RuntimeReady or NetworkReady")
	}

	version, err := client.Version(ctx, &runtimeapi.VersionRequest{})
	if err != nil {
		return err
	}
	log.G(ctx).Infof("CRI is ready at %s: %s %s (CRI %s)", address,
		version.GetRuntimeName(), version.GetRuntimeVersion(), version.GetRuntimeApiVersion())
	return nil
}
