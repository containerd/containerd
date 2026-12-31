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

package devmapper

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/containerd/containerd/v2/core/snapshots"
	"github.com/containerd/containerd/v2/core/snapshots/storage"
)

const (
	faultScriptMode   = 0o700
	faultSnapshotSize = 4096
)

// fakeSnapshotDM replaces only the external command boundary. Pool transitions,
// device ID allocation, and error composition use the real implementation.
// PATH contains no real dmsetup; unexpected commands fail closed.
func fakeSnapshotDM(t *testing.T, failures string) string {
	t.Helper()
	dir := t.TempDir()
	trace := filepath.Join(dir, "trace")
	script := `#!/bin/sh
printf '%s\n' "$*" >> "$W9_TRACE"
case "$1" in
 info) printf 'source dm-0 L--w 253 0 1 1 0\n'; exit 0 ;;
 suspend|resume|create|remove) stage="$1" ;;
 message) case "$4" in
  create_snap*) stage=snapshot ;;
  delete*) stage=delete ;;
  *) exit 99 ;;
 esac ;;
 *) exit 99 ;;
esac
case ",$W9_FAIL," in
 *",$stage,"*) printf 'injected-%s\n' "$stage" >&2; exit 1 ;;
esac
exit 0
`
	if err := os.WriteFile(filepath.Join(dir, "dmsetup"), []byte(script), faultScriptMode); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("W9_TRACE", trace)
	t.Setenv("W9_FAIL", failures)
	return trace
}

func TestSnapshotDeviceFaults(t *testing.T) {
	for _, tc := range []struct {
		name, failures string
		wantErrors     []string
		wantTarget     bool
	}{
		{"success", "", nil, true},
		{"suspend", "suspend", []string{"injected-suspend"}, false},
		{"create", "snapshot", []string{"injected-snapshot"}, true},
		{"activate", "create", []string{"injected-create"}, false},
		{"resume", "resume", []string{"injected-resume"}, false},
		{"resume-deactivate", "resume,remove", []string{"injected-resume", "injected-remove"}, true},
		{"resume-delete", "resume,delete", []string{"injected-resume", "injected-delete"}, true},
		{"create-and-resume", "snapshot,resume", []string{"injected-snapshot", "injected-resume"}, true},
		{"activate-and-resume", "create,resume", []string{"injected-create", "injected-resume"}, false},
		{"activate-resume-cleanup", "create,resume,delete", []string{"injected-create", "injected-resume", "injected-delete"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			trace := fakeSnapshotDM(t, tc.failures)
			ctx := context.Background()
			metadata, err := NewPoolMetadata(filepath.Join(t.TempDir(), "pool.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := metadata.Close(); err != nil {
					t.Error(err)
				}
			})
			source := &DeviceInfo{Name: "source", Size: 4096, State: Activated}
			if err := metadata.AddDevice(ctx, source); err != nil {
				t.Fatal(err)
			}
			before, err := metadata.GetDevice(ctx, "source")
			if err != nil {
				t.Fatal(err)
			}
			pool := &PoolDevice{poolName: "pool", metadata: metadata}
			err = pool.CreateSnapshotDevice(ctx, "source", "target", faultSnapshotSize)
			if len(tc.wantErrors) == 0 && err != nil {
				t.Fatal(err)
			}
			if len(tc.wantErrors) > 0 {
				var exitErr *exec.ExitError
				if !errors.As(err, &exitErr) {
					t.Errorf("underlying command error lost: %v", err)
				} else if !errors.Is(err, exitErr) {
					t.Errorf("underlying error identity lost: %v", err)
				}
			}
			for _, want := range tc.wantErrors {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("missing %q in returned error: %v", want, err)
				}
			}
			after, readErr := metadata.GetDevice(ctx, "source")
			if readErr != nil {
				t.Fatal(readErr)
			}
			if after.DeviceID != before.DeviceID || after.Name != before.Name || after.ParentName != before.ParentName || after.Size != before.Size {
				t.Fatalf("source identity changed: before=%+v after=%+v", before, after)
			}
			target, targetErr := metadata.GetDevice(ctx, "target")
			if tc.wantTarget && targetErr != nil {
				t.Fatal(targetErr)
			}
			if !tc.wantTarget && !errors.Is(targetErr, ErrNotFound) {
				t.Fatalf("unexpected retained target: %+v", target)
			}
			if targetErr == nil && (target.DeviceID == before.DeviceID || target.ParentName != "source") {
				t.Fatalf("invalid target ownership: %+v", target)
			}
			if targetErr == nil {
				wantState := Faulty
				switch tc.name {
				case "success":
					wantState = Activated
				case "resume-deactivate":
					wantState = Deactivating
				case "resume-delete":
					wantState = Removing
				}
				if target.State != wantState {
					t.Fatalf("target state=%v want=%v", target.State, wantState)
				}
				if wantState == Deactivating || wantState == Removing {
					if target.Error == "" {
						t.Fatal("cleanup diagnosis lost")
					}
					if err := metadata.AddDevice(ctx, &DeviceInfo{Name: "target", Size: 4096}); !errors.Is(err, ErrAlreadyExists) {
						t.Fatalf("quarantined target rebound: %v", err)
					}
				}
			}
			next := &DeviceInfo{Name: "next", Size: 4096, State: Unknown}
			if err := metadata.AddDevice(ctx, next); err != nil {
				t.Fatal(err)
			}
			if next.DeviceID == before.DeviceID || (targetErr == nil && next.DeviceID == target.DeviceID) {
				t.Fatalf("reused owned device ID: source=%+v target=%+v next=%+v", before, target, next)
			}
			if !strings.Contains(tc.failures, "resume") && tc.failures != "suspend" && after.State != Resumed {
				t.Fatalf("source not resumed: %+v", after)
			}
			commands, readErr := os.ReadFile(trace)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if strings.Contains(string(commands), "delete 1\n") || strings.Contains(string(commands), "remove --retry --force /dev/mapper/source") {
				t.Fatalf("source cleanup attempted: %s", commands)
			}
			if strings.Contains(tc.failures, "resume") && (after.State != Resuming || after.Error == "") {
				t.Fatalf("resume uncertainty not retained: %+v", after)
			}
			if tc.failures == "suspend" && strings.Contains(string(commands), "create_snap") {
				t.Fatalf("cloned after suspend failure: %s", commands)
			}
		})
	}
}

// Retry stops at fake activation failure so no real mount syscall is reached.
func TestSnapshotDeviceCallerRollback(t *testing.T) {
	for _, view := range []bool{false, true} {
		name := "prepare"
		if view {
			name = "view"
		}
		t.Run(name, func(t *testing.T) {
			fakeSnapshotDM(t, "resume")
			ctx := context.Background()
			store, err := storage.NewMetaStore(filepath.Join(t.TempDir(), "snapshots.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { store.Close() })
			meta, err := NewPoolMetadata(filepath.Join(t.TempDir(), "pool.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { meta.Close() })
			var parentID string
			err = store.WithTransaction(ctx, true, func(ctx context.Context) error {
				snap, e := storage.CreateSnapshot(ctx, snapshots.KindActive, "seed", "")
				if e != nil {
					return e
				}
				parentID = snap.ID
				_, e = storage.CommitActive(ctx, "seed", "parent", snapshots.Usage{}, snapshots.WithLabels(map[string]string{devmapperSnapshotFsType: "ext4"}))
				return e
			})
			if err != nil {
				t.Fatal(err)
			}
			s := &Snapshotter{store: store, pool: &PoolDevice{poolName: "pool", metadata: meta}, config: &Config{PoolName: "pool", BaseImageSizeBytes: 4096}}
			source := s.getDeviceName(parentID)
			if err := meta.AddDevice(ctx, &DeviceInfo{Name: source, Size: 4096, State: Activated}); err != nil {
				t.Fatal(err)
			}
			invoke := func() error {
				if view {
					_, e := s.View(ctx, "target", "parent")
					return e
				}
				_, e := s.Prepare(ctx, "target", "parent")
				return e
			}
			if err := invoke(); err == nil || !strings.Contains(err.Error(), "injected-resume") {
				t.Fatalf("missing resume failure: %v", err)
			}
			if _, err := s.Stat(ctx, "target"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("snapshot key not rolled back: %v", err)
			}
			// Failed transaction rolled the sequence back: the next key uses ID 2.
			err = store.WithTransaction(ctx, true, func(ctx context.Context) error {
				snap, e := storage.CreateSnapshot(ctx, snapshots.KindActive, "probe", "parent")
				if e != nil {
					return e
				}
				if snap.ID != "2" {
					t.Errorf("unexpected next ID %s", snap.ID)
				}
				return errors.New("rollback probe")
			})
			t.Setenv("W9_FAIL", "create")
			if err := s.pool.ResumeDevice(ctx, source); err != nil {
				t.Fatal(err)
			}
			err = invoke()
			if err == nil || !strings.Contains(err.Error(), "injected-create") {
				t.Fatalf("retry blocked before new target activation: %v", err)
			}
		})
	}
}
