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

package podoperation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/containerd/errdefs"
	"github.com/stretchr/testify/require"
)

func TestCancellationFencesLateAdmission(t *testing.T) {
	m, err := New(t.TempDir(), "boot")
	if err != nil {
		t.Fatal(err)
	}
	if err = m.Cancel(context.Background(), 1, "operation", func(context.Context, Record) error { return nil }); err != nil {
		t.Fatal(err)
	}
	_, err = m.Run(context.Background(), 1, "operation", "fingerprint", func(context.Context) ([]byte, error) { t.Fatal("late work executed"); return nil, nil })
	if !errors.Is(err, ErrDuplicate) {
		t.Fatalf("got %v", err)
	}
	reopened, err := New(m.dir, "boot")
	if err != nil {
		t.Fatal(err)
	}
	_, err = reopened.Run(context.Background(), 1, "operation", "fingerprint", func(context.Context) ([]byte, error) { t.Fatal("late work executed after restart"); return nil, nil })
	if !errors.Is(err, ErrDuplicate) {
		t.Fatalf("got %v", err)
	}
}

func TestCancelWaitsForJoinedWork(t *testing.T) {
	m, err := New(t.TempDir(), "boot")
	if err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	returned := make(chan error, 1)
	go func() {
		_, err := m.Run(context.Background(), 1, "operation", "fingerprint", func(ctx context.Context) ([]byte, error) {
			err := Join(ctx, func(child context.Context) error {
				close(entered)
				<-release
				if child.Err() == nil {
					t.Error("joined work did not observe cancellation")
				}
				return nil
			})
			return nil, err
		})
		returned <- err
	}()
	<-entered
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := m.Cancel(ctx, 1, "operation", func(context.Context, Record) error { t.Error("cleanup before work joined"); return nil }); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v", err)
	}
	close(release)
	if err := <-returned; !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
	cleanups := 0
	if err = m.Cancel(context.Background(), 1, "operation", func(context.Context, Record) error { cleanups++; return nil }); err != nil {
		t.Fatal(err)
	}
	if err = m.Cancel(context.Background(), 1, "operation", func(context.Context, Record) error { cleanups++; return nil }); err != nil {
		t.Fatal(err)
	}
	if cleanups != 1 {
		t.Fatalf("cleanup ran %d times", cleanups)
	}
}

func TestUncertainChildRequiresBackendAcknowledgement(t *testing.T) {
	m, err := New(t.TempDir(), "boot")
	require.NoError(t, err)
	childErr := errors.New("transport lost")
	_, err = m.Run(context.Background(), 1, "operation", "request", func(ctx context.Context) ([]byte, error) {
		return nil, Join(ctx, func(context.Context) error { return childErr })
	})
	require.ErrorIs(t, err, childErr)
	err = m.Cancel(context.Background(), 1, "operation", func(_ context.Context, r Record) error {
		require.True(t, r.Uncertain)
		require.Positive(t, r.ChildWork)
		return ErrUncertain
	})
	require.ErrorIs(t, err, ErrUncertain)
	// A backend can settle surviving work during the same boot. Its callback
	// must establish that result; the journal cannot infer it from a transport error.
	require.NoError(t, m.Cancel(context.Background(), 1, "operation", func(context.Context, Record) error { return nil }))
	record, err := Read(m.dir, 1, "operation")
	require.NoError(t, err)
	require.True(t, record.Settled)
	require.False(t, record.Uncertain)
	require.Zero(t, record.ChildWork)
}

func TestPreviouslyAdmittedRequestsAreRejected(t *testing.T) {
	m, err := New(t.TempDir(), "boot")
	require.NoError(t, err)
	calls := 0
	fn := func(context.Context) ([]byte, error) { calls++; return []byte("original"), nil }
	_, err = m.Run(context.Background(), 2, "operation", "fingerprint", fn)
	require.NoError(t, err)
	for _, fingerprint := range []string{"fingerprint", "changed"} {
		response, err := m.Run(context.Background(), 2, "operation", fingerprint, fn)
		require.ErrorIs(t, err, ErrDuplicate)
		require.True(t, errdefs.IsAlreadyExists(err))
		require.Nil(t, response)
	}
	require.Equal(t, 1, calls)
}

func TestFailedPreparationRecordsNoEffects(t *testing.T) {
	m, err := New(t.TempDir(), "boot")
	if err != nil {
		t.Fatal(err)
	}
	_, err = m.Run(context.Background(), 2, "operation", "request", func(context.Context) ([]byte, error) { return nil, errors.New("validation failed") })
	if err == nil {
		t.Fatal("expected validation error")
	}
	err = m.Cancel(context.Background(), 2, "operation", func(_ context.Context, r Record) error {
		if r.MayHaveEffects || r.ResourceID != "" {
			t.Fatal("validation declared effects")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestNestedFailureCannotBeClearedByOuterJoin(t *testing.T) {
	m, err := New(t.TempDir(), "boot")
	if err != nil {
		t.Fatal(err)
	}
	_, err = m.Run(context.Background(), 1, "operation", "request", func(ctx context.Context) ([]byte, error) {
		return nil, Join(ctx, func(ctx context.Context) error {
			_ = Join(ctx, func(context.Context) error { return errors.New("lost child") })
			return nil
		})
	})
	if !errors.Is(err, ErrUncertain) {
		t.Fatalf("unresolved child returned normal success: %v", err)
	}
	_, err = m.Run(context.Background(), 1, "operation", "request", func(context.Context) ([]byte, error) { t.Fatal("uncertain request was replayed"); return nil, nil })
	if !errors.Is(err, ErrDuplicate) {
		t.Fatalf("uncertain duplicate returned %v", err)
	}
	err = m.Cancel(context.Background(), 1, "operation", func(_ context.Context, r Record) error { require.True(t, r.Uncertain); return ErrUncertain })
	if !errors.Is(err, ErrUncertain) {
		t.Fatalf("got %v", err)
	}
}

func TestNestedJoinedWorkCanRecoverWithinItsOwner(t *testing.T) {
	for _, lostChild := range []bool{false, true} {
		t.Run(fmt.Sprint(lostChild), func(t *testing.T) {
			m, err := New(t.TempDir(), "boot")
			require.NoError(t, err)
			_, err = m.Run(t.Context(), 1, "operation", "request", func(ctx context.Context) ([]byte, error) {
				return nil, Join(ctx, func(ctx context.Context) error {
					childErr := Join(ctx, func(context.Context) error {
						if lostChild {
							return errors.New("lost child reply")
						}
						return nil
					})
					if lostChild {
						require.Error(t, childErr)
						require.ErrorIs(t, CheckJoined(ctx), ErrUncertain)
						require.ErrorIs(t, CanRecover(ctx, m.dir, "boot", 1, "operation"), ErrUncertain)
						return childErr
					}
					require.NoError(t, childErr)
					require.NoError(t, CheckJoined(ctx))
					require.NoError(t, CanRecover(ctx, m.dir, "boot", 1, "operation"))
					return Join(WithCleanup(ctx, ctx), func(ctx context.Context) error {
						return CheckJoined(ctx)
					})
				})
			})
			if lostChild {
				require.ErrorIs(t, err, ErrUncertain)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestInterruptedOwnerWithJoinedChildrenCanRecover(t *testing.T) {
	m, err := New(t.TempDir(), "boot")
	if err != nil {
		t.Fatal(err)
	}
	e, err := m.load(2, "operation")
	if err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	e.record.Fingerprint = "request"
	e.record.Active = true
	e.record.OwnerPID = os.Getpid()
	e.record.OwnerStart = "0"
	if err := m.save(e); err != nil {
		t.Fatal(err)
	}
	e.mu.Unlock()
	cleaned := false
	err = m.Cancel(context.Background(), 2, "operation", func(context.Context, Record) error { cleaned = true; return nil })
	if err != nil || !cleaned {
		t.Fatalf("got %v, cleaned=%v", err, cleaned)
	}
}

func TestPanicRetainsUncertainty(t *testing.T) {
	m, err := New(t.TempDir(), "boot")
	if err != nil {
		t.Fatal(err)
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Error("expected panic")
			}
		}()
		_, _ = m.Run(context.Background(), 1, "operation", "request", func(context.Context) ([]byte, error) { panic("interrupted owner") })
	}()
	err = m.Cancel(context.Background(), 1, "operation", func(_ context.Context, r Record) error { require.True(t, r.Uncertain); return ErrUncertain })
	if !errors.Is(err, ErrUncertain) {
		t.Fatal(err)
	}
}

func TestCanceledCallerDoesNotAdmitWork(t *testing.T) {
	m, err := New(t.TempDir(), "boot")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = m.Run(ctx, 1, "operation", "request", func(context.Context) ([]byte, error) { t.Fatal("cancelled request executed"); return nil, nil })
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestCleanupPanicRetainsUncertainty(t *testing.T) {
	m, err := New(t.TempDir(), "boot")
	if err != nil {
		t.Fatal(err)
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Error("expected panic")
			}
		}()
		_ = m.Cancel(context.Background(), 1, "operation", func(context.Context, Record) error { panic("interrupted cleanup") })
	}()
	err = m.Cancel(context.Background(), 1, "operation", func(_ context.Context, r Record) error { require.True(t, r.Uncertain); return ErrUncertain })
	if !errors.Is(err, ErrUncertain) {
		t.Fatal(err)
	}
}

func TestManagerRequiresPrivateAbsoluteStateDirectory(t *testing.T) {
	for _, dir := range []string{"", "relative"} {
		if _, err := New(dir, "boot"); err == nil {
			t.Fatalf("accepted %q", dir)
		}
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0777); err != nil {
		t.Fatal(err)
	}
	if _, err := New(dir, "boot"); err == nil {
		t.Fatal("accepted writable state directory")
	}
}

// Replacing the state directory with a file forces the actual persistence path
// to fail even when tests run as root.
func blockStateWrites(t *testing.T, dir string) func() {
	t.Helper()
	saved := dir + "-saved"
	if err := os.Rename(dir, saved); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, nil, 0600); err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := os.Remove(dir); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(saved, dir); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPersistenceFailuresNeverAcknowledge(t *testing.T) {
	t.Run("fence", func(t *testing.T) {
		m, err := New(filepath.Join(t.TempDir(), "state"), "boot")
		if err != nil {
			t.Fatal(err)
		}
		restore := blockStateWrites(t, m.dir)
		err = m.Cancel(context.Background(), 1, "operation", func(context.Context, Record) error { t.Fatal("cleanup without durable fence"); return nil })
		if err == nil {
			t.Fatal("failed fence was acknowledged")
		}
		restore()
		if err := m.Cancel(context.Background(), 1, "operation", func(context.Context, Record) error { return nil }); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("child intent", func(t *testing.T) {
		m, err := New(filepath.Join(t.TempDir(), "state"), "boot")
		if err != nil {
			t.Fatal(err)
		}
		_, err = m.Run(context.Background(), 1, "operation", "request", func(ctx context.Context) ([]byte, error) {
			restore := blockStateWrites(t, m.dir)
			err := Join(ctx, func(context.Context) error { t.Fatal("child dispatched without durable intent"); return nil })
			restore()
			return nil, err
		})
		if err == nil {
			t.Fatal("failed child intent returned success")
		}
	})
	t.Run("completion", func(t *testing.T) {
		m, err := New(filepath.Join(t.TempDir(), "state"), "boot")
		if err != nil {
			t.Fatal(err)
		}
		var restore func()
		err = m.Cancel(context.Background(), 1, "operation", func(context.Context, Record) error { restore = blockStateWrites(t, m.dir); return nil })
		if err == nil {
			t.Fatal("failed completion persistence was acknowledged")
		}
		restore()
		if err := m.Cancel(context.Background(), 1, "operation", func(context.Context, Record) error { t.Fatal("completed cleanup replayed"); return nil }); err != nil {
			t.Fatal(err)
		}
		r, err := Read(m.dir, 1, "operation")
		if err != nil || !r.Settled || !r.Canceled {
			t.Fatalf("retry did not persist completion fence: %+v %v", r, err)
		}
	})
}

func TestAttachedRestoreStartsCannotOutliveCancellation(t *testing.T) {
	m, err := New(t.TempDir(), "boot")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Run(context.Background(), 2, "restore", "request", func(context.Context) ([]byte, error) { return nil, nil }); err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	returned := make(chan error, 2)
	for range 2 {
		go func() {
			returned <- m.Attach(context.Background(), 2, "restore", func(ctx context.Context) error {
				entered <- struct{}{}
				<-release
				if ctx.Err() == nil {
					t.Error("attached start did not observe cancellation")
				}
				return nil
			})
		}()
	}
	<-entered
	<-entered
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	err = m.Cancel(ctx, 2, "restore", func(context.Context, Record) error { t.Error("cleanup overtook admitted starts"); return nil })
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	err = m.Attach(context.Background(), 2, "restore", func(context.Context) error { t.Fatal("late start passed fence"); return nil })
	if !errors.Is(err, ErrCanceled) {
		t.Fatal(err)
	}
	close(release)
	for range 2 {
		require.ErrorIs(t, <-returned, context.Canceled)
	}
	if err := m.Cancel(context.Background(), 2, "restore", func(context.Context, Record) error { return nil }); err != nil {
		t.Fatal(err)
	}
	reopened, err := New(m.dir, "boot")
	if err != nil {
		t.Fatal(err)
	}
	err = reopened.Attach(context.Background(), 2, "restore", func(context.Context) error { t.Fatal("late start passed durable fence"); return nil })
	if !errors.Is(err, ErrCanceled) {
		t.Fatal(err)
	}
}

func TestFailedAttachedStartRetainsUncertainty(t *testing.T) {
	m, err := New(t.TempDir(), "boot")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Run(context.Background(), 2, "restore", "request", func(context.Context) ([]byte, error) { return nil, nil }); err != nil {
		t.Fatal(err)
	}
	if err := m.Attach(context.Background(), 2, "restore", func(context.Context) error { return errors.New("start transport lost") }); err == nil {
		t.Fatal("expected start failure")
	}
	err = m.Cancel(context.Background(), 2, "restore", func(_ context.Context, r Record) error { require.True(t, r.Uncertain); return ErrUncertain })
	if !errors.Is(err, ErrUncertain) {
		t.Fatal(err)
	}
}

func TestRestoreMetadataIsReservedAcrossRecoveryAndCleanup(t *testing.T) {
	m, err := New(t.TempDir(), "boot")
	require.NoError(t, err)
	const target = `["ns","name","uid",0]`
	calls := 0
	work := func(ctx context.Context) ([]byte, error) {
		calls++
		return nil, SetResource(ctx, "original-sandbox", "backend")
	}
	_, err = m.RunWithMetadata(context.Background(), 2, "first", "request", target, work)
	require.NoError(t, err)
	reopened, err := New(m.dir, "boot")
	require.NoError(t, err)
	_, err = reopened.RunWithMetadata(context.Background(), 2, "second", "request", target, work)
	require.ErrorIs(t, err, ErrDuplicate)
	record, err := Read(m.dir, 2, "first")
	require.NoError(t, err)
	require.Equal(t, "original-sandbox", record.ResourceID)
	cleanupErr := errors.New("backend still active")
	require.ErrorIs(t, reopened.Cancel(context.Background(), 2, "first", func(context.Context, Record) error { return cleanupErr }), cleanupErr)
	_, err = reopened.RunWithMetadata(context.Background(), 2, "second", "request", target, work)
	require.ErrorIs(t, err, ErrDuplicate)
	require.NoError(t, reopened.Cancel(context.Background(), 2, "first", func(context.Context, Record) error { return nil }))
	_, err = reopened.RunWithMetadata(context.Background(), 2, "second", "request", target, work)
	require.NoError(t, err)
	_, err = reopened.RunWithMetadata(context.Background(), 2, "first", "request", target, work)
	require.ErrorIs(t, err, ErrDuplicate)
	require.Equal(t, 2, calls)
}

func TestConcurrentMetadataAdmissionRunsOneRestore(t *testing.T) {
	m, err := New(t.TempDir(), "boot")
	require.NoError(t, err)
	const count = 8
	entered := make(chan struct{})
	release := make(chan struct{})
	results := make(chan error, count)
	var calls atomic.Int32
	for i := range count {
		go func(i int) {
			_, err := m.RunWithMetadata(context.Background(), 2, fmt.Sprintf("operation-%d", i), "request", "target", func(context.Context) ([]byte, error) {
				if calls.Add(1) == 1 {
					close(entered)
				}
				<-release
				return nil, nil
			})
			results <- err
		}(i)
	}
	<-entered
	for range count - 1 {
		require.ErrorIs(t, <-results, ErrDuplicate)
	}
	close(release)
	require.NoError(t, <-results)
	require.Equal(t, int32(1), calls.Load())
}

func TestRejectedMetadataDoesNotRetainCacheEntries(t *testing.T) {
	m, err := New(t.TempDir(), "boot")
	require.NoError(t, err)
	_, err = m.RunWithMetadata(context.Background(), 2, "owner", "request", "target", func(context.Context) ([]byte, error) { return nil, nil })
	require.NoError(t, err)
	for i := range 100 {
		_, err = m.RunWithMetadata(context.Background(), 2, fmt.Sprintf("rejected-%d", i), "request", "target", func(context.Context) ([]byte, error) { t.Fatal("metadata was replaced"); return nil, nil })
		require.ErrorIs(t, err, ErrDuplicate)
	}
	require.Len(t, m.entries, 1)
	require.NoError(t, m.Cancel(context.Background(), 2, "rejected-0", func(context.Context, Record) error { return nil }))
	require.NoError(t, m.Cancel(context.Background(), 2, "owner", func(context.Context, Record) error { return nil }))
	_, err = m.RunWithMetadata(context.Background(), 2, "rejected-0", "request", "target", func(context.Context) ([]byte, error) { t.Fatal("cancellation fence was bypassed"); return nil, nil })
	require.ErrorIs(t, err, ErrDuplicate)
	_, err = m.RunWithMetadata(context.Background(), 2, "rejected-1", "request", "target", func(context.Context) ([]byte, error) { return nil, nil })
	require.NoError(t, err)
}

func TestSuccessfulHandoffsOutliveRequestContexts(t *testing.T) {
	m, err := New(t.TempDir(), "boot")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	_, err = m.RunWithMetadata(ctx, 2, "restore", "request", "target", func(context.Context) ([]byte, error) { return nil, nil })
	require.NoError(t, err)
	cancel()
	start, stop := context.WithCancel(context.Background())
	require.NoError(t, m.Attach(start, 2, "restore", func(context.Context) error { return nil }))
	stop()
	record, err := Read(m.dir, 2, "restore")
	require.NoError(t, err)
	require.True(t, record.Succeeded)
	require.False(t, record.Canceled)
	require.False(t, record.Uncertain)
	require.Zero(t, record.ChildWork)
	_, err = m.RunWithMetadata(context.Background(), 2, "other", "request", "target", func(context.Context) ([]byte, error) { t.Fatal("prepared target was replaced"); return nil, nil })
	require.ErrorIs(t, err, ErrDuplicate)
}

func TestCancellationBeforeHandoffDoesNotCommitSuccess(t *testing.T) {
	m, err := New(t.TempDir(), "boot")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	_, err = m.RunWithMetadata(ctx, 2, "restore", "request", "target", func(context.Context) ([]byte, error) { cancel(); return nil, nil })
	require.ErrorIs(t, err, context.Canceled)
	record, err := Read(m.dir, 2, "restore")
	require.NoError(t, err)
	require.False(t, record.Succeeded)
	require.ErrorIs(t, m.Attach(context.Background(), 2, "restore", func(context.Context) error { t.Fatal("failed preparation was started"); return nil }), ErrUncertain)
}

func TestAmbiguousAdmissionPersistenceRetainsMetadata(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("directory permission fault requires an unprivileged user")
	}
	m, err := New(t.TempDir(), "boot")
	require.NoError(t, err)
	require.NoError(t, os.Chmod(m.dir, 0300))
	t.Cleanup(func() { os.Chmod(m.dir, 0700) })
	dispatched := false
	_, err = m.RunWithMetadata(context.Background(), 2, "first", "request", "target", func(context.Context) ([]byte, error) { dispatched = true; return nil, nil })
	require.Error(t, err)
	require.False(t, dispatched)
	require.NoError(t, os.Chmod(m.dir, 0700))
	record, err := Read(m.dir, 2, "first")
	require.NoError(t, err)
	require.Equal(t, "target", record.Metadata)
	_, err = m.RunWithMetadata(context.Background(), 2, "second", "request", "target", func(context.Context) ([]byte, error) {
		t.Fatal("ambiguous admission lost its reservation")
		return nil, nil
	})
	require.ErrorIs(t, err, ErrDuplicate)
	require.NoError(t, m.Cancel(context.Background(), 2, "first", func(context.Context, Record) error { return nil }))
	_, err = m.RunWithMetadata(context.Background(), 2, "second", "request", "target", func(context.Context) ([]byte, error) { return nil, nil })
	require.NoError(t, err)
}

func TestAttachedLocalRejectionKeepsRestoreUsable(t *testing.T) {
	m, err := New(t.TempDir(), "boot")
	require.NoError(t, err)
	_, err = m.Run(context.Background(), 2, "restore", "request", func(context.Context) ([]byte, error) { return nil, nil })
	require.NoError(t, err)
	rejected := errors.New("container already running")
	err = m.Attach(context.Background(), 2, "restore", func(ctx context.Context) error { return BeforeEffects(ctx, rejected) })
	require.ErrorIs(t, err, rejected)
	require.NotErrorIs(t, err, ErrUncertain)
	record, err := Read(m.dir, 2, "restore")
	require.NoError(t, err)
	require.False(t, record.Uncertain)
	require.False(t, record.Canceled)
	require.Zero(t, record.ChildWork)
	require.NoError(t, m.Attach(context.Background(), 2, "restore", func(context.Context) error { return nil }))
	entered := make(chan struct{})
	release := make(chan struct{})
	result := make(chan error, 1)
	go func() {
		result <- m.Attach(context.Background(), 2, "restore", func(context.Context) error {
			close(entered)
			<-release
			return nil
		})
	}()
	<-entered
	err = m.Attach(context.Background(), 2, "restore", func(ctx context.Context) error { return BeforeEffects(ctx, rejected) })
	require.ErrorIs(t, err, rejected)
	require.NotErrorIs(t, err, ErrUncertain)
	close(release)
	require.NoError(t, <-result)
	record, err = Read(m.dir, 2, "restore")
	require.NoError(t, err)
	require.False(t, record.Uncertain)
	require.Zero(t, record.ChildWork)
}

func TestJournalCapacityRetainsExistingReplayFences(t *testing.T) {
	directory := t.TempDir()
	for i := range maxJournalRecords {
		record := Record{Version: 1, ID: fmt.Sprint(i), Kind: 1, BootID: "boot", Canceled: true, Settled: true}
		data, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		name, err := key(record.Kind, record.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(directory, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	manager, err := New(directory, "boot")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.load(1, "new-operation"); err == nil || !strings.Contains(err.Error(), "capacity reached") {
		t.Fatalf("expected journal capacity error, got %v", err)
	}
	existing, err := manager.load(1, "0")
	if err != nil {
		t.Fatal(err)
	}
	if !existing.record.Canceled || !existing.record.Settled {
		t.Fatal("journal limit lost an existing replay fence")
	}
}

func TestJournalRejectsRecordsLargerThanRecoveryCanRead(t *testing.T) {
	manager, err := New(t.TempDir(), "boot")
	if err != nil {
		t.Fatal(err)
	}
	e := &entry{record: Record{Version: 1, ID: "oversized", Kind: 1, BootID: "boot", Response: bytes.Repeat([]byte("x"), maxJournalRecordSize)}}
	if err := manager.save(e); err == nil || !strings.Contains(err.Error(), "size limit") {
		t.Fatalf("expected record size error, got %v", err)
	}
	entries, err := os.ReadDir(manager.dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatal("oversized response left durable or temporary records")
	}
}

func TestRecoveryReclaimsRuntimeOperationRecords(t *testing.T) {
	dir := t.TempDir()
	for i := range maxJournalRecords - 1 {
		id := fmt.Sprint(i)
		record := Record{Version: 1, ID: id, Kind: Checkpoint, BootID: "boot", Canceled: true, Settled: true}
		data, err := json.Marshal(record)
		require.NoError(t, err)
		name, err := key(Checkpoint, id)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), data, 0600))
	}
	manager, err := New(dir, "boot")
	require.NoError(t, err)
	work := func(context.Context) ([]byte, error) { return nil, nil }
	cleanup := func(context.Context, Record) error { return nil }
	ctx := t.Context()
	_, err = manager.Run(ctx, Restore, "prepared", "fingerprint", work)
	require.NoError(t, err)
	_, err = manager.Run(ctx, Checkpoint, "first", "fingerprint", work)
	require.ErrorContains(t, err, "capacity reached")
	require.NoError(t, manager.Cancel(ctx, Restore, "prepared", cleanup))
	for _, id := range []string{"first", "second"} {
		_, err = manager.Run(ctx, Checkpoint, id, "fingerprint", func(ctx context.Context) ([]byte, error) {
			return nil, BindCheckpoint(ctx, "source", "podsandbox", func() error { return nil })
		})
		require.NoError(t, err)
		require.False(t, manager.HasResource("source"))
	}
	_, err = Read(dir, Checkpoint, "first")
	require.ErrorIs(t, err, os.ErrNotExist)
	reopened, err := New(dir, "boot")
	require.NoError(t, err)
	_, err = reopened.Run(ctx, Restore, "third", "fingerprint", work)
	require.NoError(t, err)
	_, err = Read(dir, Checkpoint, "second")
	require.ErrorIs(t, err, os.ErrNotExist)
	legacy, err := Read(dir, Checkpoint, "0")
	require.NoError(t, err)
	require.True(t, legacy.Settled)
}
