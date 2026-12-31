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

package v2

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/containerd/containerd/v2/core/runtime"
	"github.com/containerd/errdefs"

	"github.com/containerd/containerd/api/runtime/task/v3"
)

const testRestoreDirMode = 0o755

// stubTaskService records the task RPCs shimTask.Create issues, so the
// deferred-restore tail of Create runs without a live shim.
type stubTaskService struct {
	TaskServiceClient
	createCalls int
	startCalls  int
}

func (s *stubTaskService) Create(ctx context.Context, req *task.CreateTaskRequest) (*task.CreateTaskResponse, error) {
	s.createCalls++
	return &task.CreateTaskResponse{}, nil
}

func (s *stubTaskService) Start(ctx context.Context, req *task.StartRequest) (*task.StartResponse, error) {
	s.startCalls++
	return &task.StartResponse{}, nil
}

type stubShimInstance struct {
	ShimInstance
	id     string
	bundle string
}

func (s *stubShimInstance) ID() string     { return s.id }
func (s *stubShimInstance) Bundle() string { return s.bundle }

// A trusted kata restore never lays down rootfs-diff.tar (the shim stages
// per-drive rootfs-diff.drive_N instead), and defer-start suppresses
// s.Start. The stat error from the missing rootfs-diff.tar must not leak
// out as the Create result: the shim RPC succeeded and Create must return
// the task, not the stale ENOENT.
func TestShimTaskCreateDeferredRestoreIgnoresMissingRootfsDiff(t *testing.T) {
	base := t.TempDir()
	// mirrors artifacts/<manifest-hex>: two levels below the CRI dir the
	// stat resolves into
	checkpoint := filepath.Join(base, "artifacts", "1234abcd")
	if err := os.MkdirAll(checkpoint, testRestoreDirMode); err != nil {
		t.Fatal(err)
	}

	svc := &stubTaskService{}
	s := &shimTask{
		ShimInstance: &stubShimInstance{id: "sbx", bundle: filepath.Join(base, "bundle")},
		task:         svc,
	}

	taskResult, err := s.Create(context.Background(), s.Bundle(), runtime.CreateOpts{
		RestoreFromPath: true,
		RestorePhase:    runtime.RestorePhaseSandbox,
		DeferStart:      true,
		Checkpoint:      checkpoint,
	})

	if err != nil {
		t.Fatalf("deferred restore without rootfs-diff.tar must not fail, got %v", err)
	}
	if taskResult == nil {
		t.Fatal("deferred restore must return the task")
	}
	if svc.createCalls != 1 {
		t.Fatalf("shim Create RPC calls = %d, want 1", svc.createCalls)
	}
	if svc.startCalls != 0 {
		t.Fatalf("deferred restore must not auto-start, Start calls = %d", svc.startCalls)
	}
}

// Ordinary restore keeps upstream behavior: the shim RPC runs and Start is
// issued, so the stale stat error is not observable either way.
func TestShimTaskCreateAutoStartRestoreStillStarts(t *testing.T) {
	base := t.TempDir()
	checkpoint := filepath.Join(base, "artifacts", "1234abcd")
	if err := os.MkdirAll(checkpoint, testRestoreDirMode); err != nil {
		t.Fatal(err)
	}

	svc := &stubTaskService{}
	s := &shimTask{
		ShimInstance: &stubShimInstance{id: "ctr", bundle: filepath.Join(base, "bundle")},
		task:         svc,
	}

	_, err := s.Create(context.Background(), s.Bundle(), runtime.CreateOpts{
		RestoreFromPath: true,
		Checkpoint:      checkpoint,
	})

	if !errors.Is(err, nil) && err != nil && !errdefs.IsNotFound(err) {
		t.Fatalf("unexpected error: %v", err)
	}
	if err != nil {
		t.Fatalf("restore without rootfs-diff.tar must not fail: %v", err)
	}
	if svc.startCalls != 1 {
		t.Fatalf("auto-start restore must call Start once, got %d", svc.startCalls)
	}
}
