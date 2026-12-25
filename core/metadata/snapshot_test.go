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

package metadata

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/core/leases"
	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/core/snapshots"
	"github.com/containerd/containerd/v2/pkg/filters"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/errdefs"
)

func snapshotLease(ctx context.Context, t *testing.T, db *DB, sn string) (context.Context, func(string) bool) {
	lm := NewLeaseManager(db)
	l, err := lm.Create(ctx, leases.WithRandomID())
	if err != nil {
		t.Fatal(err)
	}
	ltype := fmt.Sprintf("%s/%s", bucketKeyObjectSnapshots, sn)

	t.Cleanup(func() {
		lm.Delete(ctx, l)

	})
	return leases.WithLease(ctx, l.ID), func(id string) bool {
		resources, err := lm.ListResources(ctx, l)
		if err != nil {
			t.Error(err)
		}
		for _, r := range resources {
			if r.Type == ltype && r.ID == id {
				return true
			}
		}
		return false
	}
}

func TestSnapshotterWithRef(t *testing.T) {
	ctx, db := testDB(t, withSnapshotter("tmp", func(string) (snapshots.Snapshotter, error) {
		return NewTmpSnapshotter(), nil
	}))
	snapshotter := "tmp"
	ctx1, leased1 := snapshotLease(ctx, t, db, snapshotter)
	sn := db.Snapshotter(snapshotter)

	key1 := "test1"
	test1opt := snapshots.WithLabels(
		map[string]string{
			snapshots.LabelSnapshotRef: key1,
		},
	)

	key1t := "test1-tmp"
	_, err := sn.Prepare(ctx1, key1t, "", test1opt)
	if err != nil {
		t.Fatal(err)
	}
	if !leased1(key1t) {
		t.Errorf("no lease for %q", key1t)
	}

	err = sn.Commit(ctx1, key1, key1t, test1opt)
	if err != nil {
		t.Fatal(err)
	}
	if !leased1(key1) {
		t.Errorf("no lease for %q", key1)
	}
	if leased1(key1t) {
		t.Errorf("lease should be removed for %q", key1t)
	}

	ctx2 := namespaces.WithNamespace(ctx, "testing2")

	_, err = sn.Prepare(ctx2, key1t, "", test1opt)
	if err == nil {
		t.Fatal("expected already exists error")
	} else if !errdefs.IsAlreadyExists(err) {
		t.Fatal(err)
	}

	// test1 should now be in the namespace
	_, err = sn.Stat(ctx2, key1)
	if err != nil {
		t.Fatal(err)
	}

	key2t := "test2-tmp"
	key2 := "test2"
	test2opt := snapshots.WithLabels(
		map[string]string{
			snapshots.LabelSnapshotRef: key2,
		},
	)

	_, err = sn.Prepare(ctx2, key2t, key1, test2opt)
	if err != nil {
		t.Fatal(err)
	}

	// In original namespace, but not committed
	_, err = sn.Prepare(ctx1, key2t, key1, test2opt)
	if err != nil {
		t.Fatal(err)
	}
	if !leased1(key2t) {
		t.Errorf("no lease for %q", key2t)
	}
	if leased1(key2) {
		t.Errorf("lease for %q should not exist yet", key2)
	}

	err = sn.Commit(ctx2, key2, key2t, test2opt)
	if err != nil {
		t.Fatal(err)
	}

	// See note in Commit function for why
	// this does not return ErrAlreadyExists
	err = sn.Commit(ctx1, key2, key2t, test2opt)
	if err != nil {
		t.Fatal(err)
	}

	ctx2, leased2 := snapshotLease(ctx2, t, db, snapshotter)
	if leased2(key2) {
		t.Errorf("new lease should not have previously created snapshots")
	}
	// This should error out, already exists in namespace
	// despite mismatched parent
	key2ta := "test2-tmp-again"
	_, err = sn.Prepare(ctx2, key2ta, "", test2opt)
	if err == nil {
		t.Fatal("expected already exists error")
	} else if !errdefs.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	if !leased2(key2) {
		t.Errorf("no lease for %q", key2)
	}

	// In original namespace, but already exists
	_, err = sn.Prepare(ctx, key2ta, key1, test2opt)
	if err == nil {
		t.Fatal("expected already exists error")
	} else if !errdefs.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	if leased1(key2ta) {
		t.Errorf("should not have lease for non-existent snapshot %q", key2ta)
	}

	// Now try a third namespace

	ctx3 := namespaces.WithNamespace(ctx, "testing3")
	ctx3, leased3 := snapshotLease(ctx3, t, db, snapshotter)

	// This should error out, matching parent not found
	_, err = sn.Prepare(ctx3, key2t, "", test2opt)
	if err != nil {
		t.Fatal(err)
	}

	// Remove, not going to use yet
	err = sn.Remove(ctx3, key2t)
	if err != nil {
		t.Fatal(err)
	}

	_, err = sn.Prepare(ctx3, key2t, key1, test2opt)
	if err == nil {
		t.Fatal("expected not error")
	} else if !errdefs.IsNotFound(err) {
		t.Fatal(err)
	}
	if leased3(key1) {
		t.Errorf("lease for %q should not have been created", key1)
	}

	_, err = sn.Prepare(ctx3, key1t, "", test1opt)
	if err == nil {
		t.Fatal("expected already exists error")
	} else if !errdefs.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	if !leased3(key1) {
		t.Errorf("no lease for %q", key1)
	}

	_, err = sn.Prepare(ctx3, "test2-tmp", "test1", test2opt)
	if err == nil {
		t.Fatal("expected already exists error")
	} else if !errdefs.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	if !leased3(key2) {
		t.Errorf("no lease for %q", key2)
	}
}

func TestFilterInheritedLabels(t *testing.T) {
	tests := []struct {
		labels   map[string]string
		expected map[string]string
	}{
		{
			nil,
			nil,
		},
		{
			map[string]string{},
			map[string]string{},
		},
		{
			map[string]string{"": ""},
			map[string]string{},
		},
		{
			map[string]string{"foo": "bar"},
			map[string]string{},
		},
		{
			map[string]string{inheritedLabelsPrefix + "foo": "bar"},
			map[string]string{inheritedLabelsPrefix + "foo": "bar"},
		},
		{
			map[string]string{inheritedLabelsPrefix + "foo": "bar", "qux": "qaz"},
			map[string]string{inheritedLabelsPrefix + "foo": "bar"},
		},
	}

	for _, test := range tests {
		if actual := snapshots.FilterInheritedLabels(test.labels); !reflect.DeepEqual(actual, test.expected) {
			t.Fatalf("expected %v but got %v", test.expected, actual)
		}
	}
}

type tmpSnapshotter struct {
	l         sync.Mutex
	snapshots map[string]snapshots.Info
	targets   map[string][]string
}

// cleanerSnapshotter records calls to Remove and Cleanup on a backend
// snapshotter.
type cleanerSnapshotter struct {
	snapshots.Snapshotter
	mu      sync.Mutex
	calls   []string
	cleanup func() error
	// removeErr, when set, is returned by the second call to Remove.
	removeErr error
	removes   int
}

func (s *cleanerSnapshotter) Remove(ctx context.Context, key string) error {
	s.mu.Lock()
	s.calls = append(s.calls, "remove")
	s.removes++
	fail := s.removeErr != nil && s.removes == 2
	s.mu.Unlock()
	if fail {
		return s.removeErr
	}
	return s.Snapshotter.Remove(ctx, key)
}

func (s *cleanerSnapshotter) Cleanup(ctx context.Context) error {
	s.mu.Lock()
	s.calls = append(s.calls, "cleanup")
	s.mu.Unlock()
	return s.cleanup()
}

func (s *cleanerSnapshotter) record() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.calls...)
}

func TestSnapshotterCleanup(t *testing.T) {
	cleanupErr := errors.New("cleanup failed")
	removeErr := errors.New("remove failed")
	for _, tc := range []struct {
		name      string
		removeErr error
		cleanup   error
		expected  []error
	}{
		{name: "Success"},
		{name: "NotImplemented", cleanup: errdefs.ErrNotImplemented},
		{name: "Error", cleanup: cleanupErr, expected: []error{cleanupErr}},
		// Cleanup releases the snapshots removed before the sweep failed.
		{name: "PartialSweep", removeErr: removeErr, expected: []error{removeErr}},
		{name: "PartialSweepError", removeErr: removeErr, cleanup: cleanupErr, expected: []error{removeErr, cleanupErr}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := &cleanerSnapshotter{Snapshotter: NewTmpSnapshotter(), removeErr: tc.removeErr}
			ctx, db := testDB(t, withSnapshotter("cleaner", func(string) (snapshots.Snapshotter, error) {
				return backend, nil
			}))
			sn := db.ss["cleaner"]

			var locked bool
			backend.cleanup = func() error {
				// Cleanup must run after the snapshotter lock is released.
				if sn.l.TryLock() {
					sn.l.Unlock()
				} else {
					locked = true
				}
				return tc.cleanup
			}

			for _, key := range []string{"unreferenced-1", "unreferenced-2"} {
				if _, err := sn.Prepare(ctx, key, ""); err != nil {
					t.Fatal(err)
				}
				if err := sn.Remove(ctx, key); err != nil {
					t.Fatal(err)
				}
			}

			_, err := sn.garbageCollect(ctx)
			if tc.expected == nil && err != nil {
				t.Fatalf("garbageCollect() = %v, want nil", err)
			}
			for _, expected := range tc.expected {
				if !errors.Is(err, expected) {
					t.Errorf("garbageCollect() = %v, want error matching %v", err, expected)
				}
			}
			if locked {
				t.Fatal("cleanup called while holding the snapshotter lock")
			}
			if calls := backend.record(); !slices.Equal(calls, []string{"remove", "remove", "cleanup"}) {
				t.Fatalf("backend calls = %v, want [remove remove cleanup]", calls)
			}
		})
	}
}

func NewTmpSnapshotter() snapshots.Snapshotter {
	return &tmpSnapshotter{
		snapshots: map[string]snapshots.Info{},
		targets:   map[string][]string{},
	}
}

func (s *tmpSnapshotter) Stat(ctx context.Context, key string) (snapshots.Info, error) {
	s.l.Lock()
	defer s.l.Unlock()
	i, ok := s.snapshots[key]
	if !ok {
		return snapshots.Info{}, errdefs.ErrNotFound
	}
	return i, nil
}

func (s *tmpSnapshotter) Update(ctx context.Context, info snapshots.Info, fieldpaths ...string) (snapshots.Info, error) {
	s.l.Lock()
	defer s.l.Unlock()

	i, ok := s.snapshots[info.Name]
	if !ok {
		return snapshots.Info{}, errdefs.ErrNotFound
	}

	maps.Copy(i.Labels, info.Labels)

	s.snapshots[i.Name] = i

	return i, nil
}

func (s *tmpSnapshotter) Usage(ctx context.Context, key string) (snapshots.Usage, error) {
	s.l.Lock()
	defer s.l.Unlock()
	_, ok := s.snapshots[key]
	if !ok {
		return snapshots.Usage{}, errdefs.ErrNotFound
	}
	return snapshots.Usage{}, nil
}

func (s *tmpSnapshotter) Mounts(ctx context.Context, key string) ([]mount.Mount, error) {
	s.l.Lock()
	defer s.l.Unlock()
	_, ok := s.snapshots[key]
	if !ok {
		return nil, errdefs.ErrNotFound
	}
	return []mount.Mount{}, nil
}

func (s *tmpSnapshotter) Prepare(ctx context.Context, key, parent string, opts ...snapshots.Opt) ([]mount.Mount, error) {
	return s.create(ctx, key, parent, snapshots.KindActive, opts...)
}

func (s *tmpSnapshotter) View(ctx context.Context, key, parent string, opts ...snapshots.Opt) ([]mount.Mount, error) {
	return s.create(ctx, key, parent, snapshots.KindView, opts...)
}

func (s *tmpSnapshotter) create(ctx context.Context, key, parent string, kind snapshots.Kind, opts ...snapshots.Opt) ([]mount.Mount, error) {
	s.l.Lock()
	defer s.l.Unlock()

	var base snapshots.Info
	for _, opt := range opts {
		if err := opt(&base); err != nil {
			return nil, err
		}
	}
	base.Name = key
	base.Kind = kind

	target := base.Labels[snapshots.LabelSnapshotRef]
	if target != "" {
		for _, name := range s.targets[target] {
			if s.snapshots[name].Parent == parent {
				return nil, fmt.Errorf("found target: %w", errdefs.ErrAlreadyExists)
			}
		}
	}

	if parent != "" {
		_, ok := s.snapshots[parent]
		if !ok {
			return nil, errdefs.ErrNotFound
		}
		base.Parent = parent
	}

	ts := time.Now().UTC()
	base.Created = ts
	base.Updated = ts

	s.snapshots[base.Name] = base

	return []mount.Mount{}, nil
}

func (s *tmpSnapshotter) Commit(ctx context.Context, name, key string, opts ...snapshots.Opt) error {
	s.l.Lock()
	defer s.l.Unlock()

	var base snapshots.Info
	for _, opt := range opts {
		if err := opt(&base); err != nil {
			return err
		}
	}
	base.Name = name
	base.Kind = snapshots.KindCommitted

	if _, ok := s.snapshots[name]; ok {
		return fmt.Errorf("found name: %w", errdefs.ErrAlreadyExists)
	}

	src, ok := s.snapshots[key]
	if !ok {
		return errdefs.ErrNotFound
	}
	if src.Kind == snapshots.KindCommitted {
		return errdefs.ErrInvalidArgument
	}
	base.Parent = src.Parent

	ts := time.Now().UTC()
	base.Created = ts
	base.Updated = ts

	s.snapshots[name] = base
	delete(s.snapshots, key)

	if target := base.Labels[snapshots.LabelSnapshotRef]; target != "" {
		s.targets[target] = append(s.targets[target], name)
	}

	return nil
}

func (s *tmpSnapshotter) Remove(ctx context.Context, key string) error {
	s.l.Lock()
	defer s.l.Unlock()

	sn, ok := s.snapshots[key]
	if !ok {
		return errdefs.ErrNotFound
	}
	delete(s.snapshots, key)

	// scan and remove all instances of name as a target
	for ref, names := range s.targets {
		for i := range names {
			if names[i] == sn.Name {
				if len(names) == 1 {
					delete(s.targets, ref)
				} else {
					copy(names[i:], names[i+1:])
					s.targets[ref] = names[:len(names)-1]
				}
				break
			}
		}
	}

	return nil
}

func (s *tmpSnapshotter) Walk(ctx context.Context, fn snapshots.WalkFunc, fs ...string) error {
	s.l.Lock()
	defer s.l.Unlock()

	filter, err := filters.ParseAll(fs...)
	if err != nil {
		return err
	}

	// call func for each
	for _, i := range s.snapshots {
		if filter.Match(adaptSnapshot(i)) {
			if err := fn(ctx, i); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *tmpSnapshotter) Close() error {
	return nil
}

// parentChainSnapshotter behaves like a remote snapshotter in parallel unpack:
// the extraction Prepare carries no parent, so it looks up the parent through
// the LabelSnapshotParentChainID label, and reports an existing target that is
// committed on that parent as AlreadyExists.
type parentChainSnapshotter struct {
	*tmpSnapshotter
}

func (s *parentChainSnapshotter) Prepare(ctx context.Context, key, parent string, opts ...snapshots.Opt) ([]mount.Mount, error) {
	var base snapshots.Info
	for _, opt := range opts {
		if err := opt(&base); err != nil {
			return nil, err
		}
	}
	target := base.Labels[snapshots.LabelSnapshotRef]
	parentChainID := base.Labels[snapshots.LabelSnapshotParentChainID]
	if parent == "" && target != "" && parentChainID != "" {
		s.l.Lock()
		for _, pname := range s.targets[parentChainID] {
			for _, name := range s.targets[target] {
				if s.snapshots[name].Parent == pname {
					s.l.Unlock()
					return nil, fmt.Errorf("found target on parent chain: %w", errdefs.ErrAlreadyExists)
				}
			}
		}
		s.l.Unlock()
	}
	return s.tmpSnapshotter.Prepare(ctx, key, parent, opts...)
}

// TestSnapshotterWithRefParentChainID verifies that a target the backend
// reports as AlreadyExists for a Prepare without parent is found on the
// parent named by LabelSnapshotParentChainID, and is linked to that parent
// in the metadata store.
func TestSnapshotterWithRefParentChainID(t *testing.T) {
	ctx, db := testDB(t, withSnapshotter("remote", func(string) (snapshots.Snapshotter, error) {
		return &parentChainSnapshotter{tmpSnapshotter: NewTmpSnapshotter().(*tmpSnapshotter)}, nil
	}))
	sn := db.Snapshotter("remote")

	const (
		chain0 = "chain0"
		chain1 = "chain1"
	)
	layer0 := snapshots.WithLabels(map[string]string{
		snapshots.LabelSnapshotRef: chain0,
	})
	layer1 := snapshots.WithLabels(map[string]string{
		snapshots.LabelSnapshotRef:           chain1,
		snapshots.LabelSnapshotParentChainID: chain0,
	})

	// Unpack the two layers sequentially in the first namespace, so the
	// backend holds chain1 committed on chain0.
	ctx1, _ := snapshotLease(ctx, t, db, "remote")
	if _, err := sn.Prepare(ctx1, "extract-0", "", layer0); err != nil {
		t.Fatal(err)
	}
	if err := sn.Commit(ctx1, chain0, "extract-0", layer0); err != nil {
		t.Fatal(err)
	}
	if _, err := sn.Prepare(ctx1, "extract-1", chain0, layer1); err != nil {
		t.Fatal(err)
	}
	if err := sn.Commit(ctx1, chain1, "extract-1", layer1); err != nil {
		t.Fatal(err)
	}

	// Unpack the same layers in parallel in a second namespace: neither
	// Prepare carries a parent.
	ctx2, leased2 := snapshotLease(namespaces.WithNamespace(ctx, "testing2"), t, db, "remote")
	if _, err := sn.Prepare(ctx2, "extract-0", "", layer0); !errdefs.IsAlreadyExists(err) {
		t.Fatalf("expected already exists error for %q, got %v", chain0, err)
	}
	if _, err := sn.Prepare(ctx2, "extract-1", "", layer1); !errdefs.IsAlreadyExists(err) {
		t.Fatalf("expected already exists error for %q, got %v", chain1, err)
	}
	if !leased2(chain1) {
		t.Errorf("no lease for %q", chain1)
	}

	info, err := sn.Stat(ctx2, chain1)
	if err != nil {
		t.Fatal(err)
	}
	if info.Parent != chain0 {
		t.Fatalf("expected %q to have parent %q, got %q", chain1, chain0, info.Parent)
	}

	// The parent records chain1 as its child, so it cannot be removed
	// from under it.
	if err := sn.Remove(ctx2, chain0); !errdefs.IsFailedPrecondition(err) {
		t.Fatalf("expected failed precondition removing parent %q, got %v", chain0, err)
	}

	// Without the parent in the namespace, the target is not found, as
	// before.
	ctx3 := namespaces.WithNamespace(ctx, "testing3")
	if _, err := sn.Prepare(ctx3, "extract-1", "", layer1); !errdefs.IsNotFound(err) {
		t.Fatalf("expected not found error for %q without its parent, got %v", chain1, err)
	}
}
