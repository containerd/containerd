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

package tasks

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/core/images/imagetest"
	"github.com/containerd/containerd/v2/core/runtime"
	"github.com/containerd/containerd/v2/pkg/protobuf/proto"
	"github.com/containerd/errdefs/pkg/errgrpc"
	"github.com/containerd/typeurl/v2"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/anypb"

	api "github.com/containerd/containerd/api/services/tasks/v1"
)

// Only the external runtime is replaced. Checkpoint, tar creation, descriptor
// serialization and the filesystem content store execute their real code.
type checkpointTestContainers struct {
	containers.Store
	container containers.Container
}

func (s checkpointTestContainers) Get(_ context.Context, id string) (containers.Container, error) {
	if id != s.container.ID {
		return containers.Container{}, errors.New("unexpected container ID")
	}
	return s.container, nil
}

type checkpointTestRuntime struct {
	runtime.PlatformRuntime
	task runtime.Task
}

func (r checkpointTestRuntime) Get(_ context.Context, id string) (runtime.Task, error) {
	if id != "source" {
		return nil, errors.New("unexpected runtime task ID")
	}
	return r.task, nil
}

type checkpointTestTask struct {
	runtime.Task
}

func (checkpointTestTask) Checkpoint(_ context.Context, path string, _ *anypb.Any) error {
	const checkpointMemoryFileMode = 0o600
	return os.WriteFile(filepath.Join(path, "memory"), []byte("checkpoint-memory"), checkpointMemoryFileMode)
}

func checkpointTestService(t *testing.T) (*local, content.Store, *anypb.Any) {
	t.Helper()
	store := imagetest.NewContentStore(context.Background(), t).Store
	spec := &anypb.Any{TypeUrl: "test.oci.spec", Value: []byte(`{"process":{"args":["redis-server"]}}`)}
	return &local{
		containers: checkpointTestContainers{container: containers.Container{ID: "source", Runtime: containers.RuntimeInfo{Name: "io.containerd.kata.v2"}, Spec: spec}},
		v2Runtime:  checkpointTestRuntime{task: checkpointTestTask{}},
		store:      store,
	}, store, spec
}

func TestCheckpointPackagesDefaultAndFirstState(t *testing.T) {
	const expectedDescriptorCount = 2
	for _, state := range []string{"", "FIRST_CKPT"} {
		t.Run("state="+state, func(t *testing.T) {
			service, store, spec := checkpointTestService(t)
			ctx := context.Background()
			response, err := service.Checkpoint(ctx, &api.CheckpointTaskRequest{ContainerID: "source", CriuState: state})
			if err != nil {
				t.Fatal(err)
			}
			if len(response.Descriptors) != expectedDescriptorCount {
				t.Fatalf("got %d descriptors, want task archive and config", len(response.Descriptors))
			}
			if response.Descriptors[0].MediaType != images.MediaTypeContainerd1Checkpoint || response.Descriptors[1].MediaType != images.MediaTypeContainerd1CheckpointConfig {
				t.Fatalf("unexpected checkpoint media types: %v", response.Descriptors)
			}
			archiveBytes := checkpointTestRead(t, ctx, store, response.Descriptors[0].Digest)
			reader := tar.NewReader(bytes.NewReader(archiveBytes))
			found := false
			for {
				header, err := reader.Next()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				if header.Name == "memory" {
					body, err := io.ReadAll(reader)
					if err != nil {
						t.Fatal(err)
					}
					if string(body) != "checkpoint-memory" {
						t.Fatalf("unexpected archived memory: %q", body)
					}
					found = true
				}
			}
			if !found {
				t.Fatal("checkpoint memory missing from archive")
			}
			var actual anypb.Any
			if err := proto.Unmarshal(checkpointTestRead(t, ctx, store, response.Descriptors[1].Digest), &actual); err != nil {
				t.Fatal(err)
			}
			if actual.TypeUrl != spec.TypeUrl || !bytes.Equal(actual.Value, spec.Value) {
				t.Fatalf("checkpoint config mismatch: %v", &actual)
			}
		})
	}
}

func checkpointTestRead(t *testing.T, ctx context.Context, store content.Store, dgst string) []byte {
	t.Helper()
	body, err := content.ReadBlob(ctx, store, ocispec.Descriptor{Digest: digest.Digest(dgst)})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestCheckpointPreservesExplicitOtherStates(t *testing.T) {
	for _, state := range []string{"PRE_DUMP", "LAST_CKPT", "OTHER"} {
		t.Run(state, func(t *testing.T) {
			service, _, _ := checkpointTestService(t)
			service.store = nil // Other states must not attempt content packaging.
			response, err := service.Checkpoint(context.Background(), &api.CheckpointTaskRequest{ContainerID: "source", CriuState: state})
			if err != nil {
				t.Fatal(err)
			}
			if len(response.Descriptors) != 0 {
				t.Fatalf("got descriptors for explicit state %q", state)
			}
		})
	}
}

type checkpointFailingStore struct {
	content.Store
	failAt int
	calls  int
	err    error
}

func (s *checkpointFailingStore) Writer(ctx context.Context, opts ...content.WriterOpt) (content.Writer, error) {
	s.calls++
	if s.calls == s.failAt {
		return nil, s.err
	}
	return s.Store.Writer(ctx, opts...)
}

func TestCheckpointPackagingErrorPropagates(t *testing.T) {
	for _, state := range []string{"", "FIRST_CKPT"} {
		for _, failAt := range []int{1, 2} {
			t.Run(state+string(rune('0'+failAt)), func(t *testing.T) {
				service, store, _ := checkpointTestService(t)
				failure := errors.New("packaging store unavailable")
				failingStore := &checkpointFailingStore{Store: store, failAt: failAt, err: failure}
				service.store = failingStore
				response, err := service.Checkpoint(context.Background(), &api.CheckpointTaskRequest{ContainerID: "source", CriuState: state})
				if err == nil || response != nil {
					t.Fatalf("packaging failure returned response=%v err=%v", response, err)
				}
				if failingStore.calls != failAt {
					t.Fatalf("packaging failed after %d writer calls, want injected stage %d", failingStore.calls, failAt)
				}
				if failAt == 1 {
					if !errors.Is(err, failure) {
						t.Fatalf("archive error lost injected failure: %v", err)
					}
				} else {
					want := status.Convert(errgrpc.ToGRPC(failure))
					got, ok := status.FromError(err)
					if !ok || got.Code() != want.Code() || got.Message() != want.Message() {
						t.Fatalf("config error = %v, want converted injected failure %v", err, want.Err())
					}
				}
			})
		}
	}
}

var _ typeurl.Any = (*anypb.Any)(nil)
