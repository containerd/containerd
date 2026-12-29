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

package restoreintent

import (
	"context"
	"encoding/json"
	"path/filepath"
	"sync"
	"testing"

	"github.com/containerd/containerd/v2/core/metadata"
	"github.com/containerd/containerd/v2/core/sandbox"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"go.etcd.io/bbolt"
)

const sessionDBFileMode = 0o600

func w11DB(t *testing.T, path string) (*bbolt.DB, *metadata.DB) {
	t.Helper()
	db, err := bbolt.Open(path, sessionDBFileMode, nil)
	if err != nil {
		t.Fatal(err)
	}
	m := metadata.NewDB(db, nil, nil)
	if err := m.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	return db, m
}

func TestW11SessionReopenAndConflicts(t *testing.T) {
	root := t.TempDir()
	digest := w11Put(t, root, w11Manifest())
	path := filepath.Join(t.TempDir(), "metadata.db")
	db, m := w11DB(t, path)
	defer func() { db.Close() }()
	ctx := namespaces.WithNamespace(context.Background(), "k8s.io")
	// Existing coordination metadata, not a running CRI sandbox or resource claim.
	if _, err := metadata.NewSandboxStore(m).Create(ctx, sandbox.Sandbox{ID: "target", Runtime: sandbox.RuntimeOpts{Name: "io.test"}}); err != nil {
		t.Fatal(err)
	}
	p := TargetPolicy{Namespace: "k8s.io", PodUID: "pod-uid", Attempt: 2, SandboxID: "target", Digest: digest}
	svc := &Sessions{DB: m, Root: root}
	prepared, err := svc.Prepare(ctx, p)
	if err != nil {
		t.Fatalf("prepare failed: %v", err)
	}
	if prepared.WorkloadName != "" || prepared.Role != "" || prepared.WorkloadID != "" || prepared.Policy != p {
		t.Fatal("prepare assigned CID or changed policy")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, m = w11DB(t, path)
	svc = &Sessions{DB: m, Root: root}
	if _, err := svc.Prepare(ctx, p); err != nil {
		t.Fatalf("exact prepare reentry failed: %v", err)
	}
	bound, err := svc.Bind(ctx, p, "app", "workload", "late-cid")
	if err != nil {
		t.Fatalf("late bind: %v", err)
	}
	if bound.WorkloadName != "app" || bound.Role != "workload" || bound.WorkloadID != "late-cid" {
		t.Fatal("workload binding not persisted")
	}
	required, err := svc.RequireBound(ctx, p, "late-cid")
	if err != nil {
		t.Fatalf("require exact binding: %v", err)
	}
	if required != bound {
		t.Fatalf("required session = %+v, want exact persisted %+v", required, bound)
	}
	for _, tc := range []struct {
		name string
		p    TargetPolicy
		cid  string
	}{
		{name: "different workload", p: p, cid: "different-cid"},
		{name: "different policy", p: func() TargetPolicy { changed := p; changed.PodUID = "other"; return changed }(), cid: "late-cid"},
	} {
		if _, err := svc.RequireBound(ctx, tc.p, tc.cid); err == nil {
			t.Fatalf("%s accepted", tc.name)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, m = w11DB(t, path)
	svc = &Sessions{DB: m, Root: root}
	if _, err := svc.Bind(ctx, p, "app", "workload", "late-cid"); err != nil {
		t.Fatalf("exact persisted reentry: %v", err)
	}
	for _, tc := range []struct{ name, role, cid string }{{"other", "workload", "late-cid"}, {"app", "infra", "late-cid"}, {"app", "workload", "different-cid"}} {
		if _, err := svc.Bind(ctx, p, tc.name, tc.role, tc.cid); err == nil {
			t.Fatal("conflicting workload accepted")
		}
	}
	if err := svc.Unbind(ctx, p, "different-cid"); err == nil {
		t.Fatal("different CID unbound session")
	}
	if err := svc.Unbind(ctx, p, "late-cid"); err != nil {
		t.Fatalf("unbind failed: %v", err)
	}
	rebound, err := svc.Bind(ctx, p, "replacement", "workload", "replacement-cid")
	if err != nil || rebound.WorkloadID != "replacement-cid" {
		t.Fatalf("rebind after rollback failed: %+v, %v", rebound, err)
	}

	for _, field := range []string{"pod", "attempt", "sid", "namespace", "digest"} {
		changed := p
		switch field {
		case "pod":
			changed.PodUID = "other"
		case "attempt":
			changed.Attempt++
		case "sid":
			changed.SandboxID = "other"
		case "namespace":
			changed.Namespace = "other"
		case "digest":
			changed.Digest = "sha256:bad"
		}
		if _, err := svc.Bind(ctx, changed, "app", "workload", "late-cid"); err == nil {
			t.Fatalf("cross %s accepted", field)
		}
	}
}

func TestW11RequireBoundRejectsNonWorkloadRole(t *testing.T) {
	root := t.TempDir()
	digest := w11Put(t, root, w11Manifest())
	db, m := w11DB(t, filepath.Join(t.TempDir(), "db"))
	defer db.Close()
	ctx := namespaces.WithNamespace(context.Background(), "k8s.io")
	if _, err := metadata.NewSandboxStore(m).Create(ctx, sandbox.Sandbox{ID: "target", Runtime: sandbox.RuntimeOpts{Name: "io.test"}}); err != nil {
		t.Fatal(err)
	}
	p := TargetPolicy{Namespace: "k8s.io", PodUID: "uid", SandboxID: "target", Digest: digest}
	stored := Prepared{Version: sessionVersion, Policy: p, WorkloadName: "app", Role: "infra", WorkloadID: "cid"}
	raw, err := json.Marshal(stored)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Update(func(tx *bbolt.Tx) error {
		bucket, err := tx.CreateBucketIfNotExists(sessionsBucket)
		if err != nil {
			return err
		}
		return bucket.Put([]byte(p.SandboxID), raw)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := (&Sessions{DB: m, Root: root}).RequireBound(ctx, p, "cid"); err == nil {
		t.Fatal("non-workload role accepted")
	}
}

func TestW11ConcurrentCIDBinding(t *testing.T) {
	root := t.TempDir()
	digest := w11Put(t, root, w11Manifest())
	db, m := w11DB(t, filepath.Join(t.TempDir(), "db"))
	defer db.Close()
	ctx := namespaces.WithNamespace(context.Background(), "k8s.io")
	if _, err := metadata.NewSandboxStore(m).Create(ctx, sandbox.Sandbox{ID: "target", Runtime: sandbox.RuntimeOpts{Name: "io.test"}}); err != nil {
		t.Fatal(err)
	}
	p := TargetPolicy{Namespace: "k8s.io", PodUID: "uid", SandboxID: "target", Digest: digest}
	svc := &Sessions{DB: m, Root: root}
	if _, err := svc.Prepare(ctx, p); err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 2)
	var wg sync.WaitGroup
	for _, cid := range []string{"cid-a", "cid-b"} {
		wg.Add(1)
		go func(cid string) { defer wg.Done(); _, err := svc.Bind(ctx, p, "app", "workload", cid); results <- err }(cid)
	}
	wg.Wait()
	close(results)
	success := 0
	for err := range results {
		if err == nil {
			success++
		}
	}
	if success != 1 {
		t.Fatalf("concurrent different CID successes=%d, want 1", success)
	}
}
