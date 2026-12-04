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
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func newRetirementOperation(t *testing.T, kind int32) (*Manager, string) {
	t.Helper()
	manager, err := New(t.TempDir(), "boot")
	require.NoError(t, err)
	_, err = manager.RunWithMetadata(t.Context(), kind, "operation", "request", "metadata", func(ctx context.Context) ([]byte, error) { return nil, SetResource(ctx, "sandbox", "podsandbox") })
	require.NoError(t, err)
	return manager, "operation"
}

func TestRetirementPreservesMetadataAcrossReopen(t *testing.T) {
	manager, id := newRetirementOperation(t, 2)
	barriers := 0
	require.NoError(t, manager.RetireResource(t.Context(), "sandbox", func(_ context.Context, record Record) error { barriers++; require.Equal(t, id, record.ID); return nil }))
	record, err := Read(manager.dir, 2, id)
	require.NoError(t, err)
	require.True(t, record.Canceled)
	require.True(t, record.BackendQuiesced)
	require.False(t, record.CleanupRequested)
	require.False(t, record.Settled)
	reopened, err := New(manager.dir, "boot")
	require.NoError(t, err)
	require.Empty(t, reopened.RecoveryRecords())
	_, err = reopened.RunWithMetadata(t.Context(), 2, "other", "other", "metadata", func(context.Context) ([]byte, error) {
		t.Fatal("normal stop released sandbox metadata")
		return nil, nil
	})
	require.ErrorIs(t, err, ErrDuplicate)
	require.NoError(t, reopened.RetireResource(t.Context(), "sandbox", func(context.Context, Record) error {
		t.Fatal("retirement replayed native barrier after its shim disappeared")
		return nil
	}))
	require.NoError(t, reopened.Cancel(t.Context(), 2, id, func(_ context.Context, record Record) error {
		require.True(t, record.BackendQuiesced)
		require.False(t, record.BackendSettled)
		return nil
	}))
	record, err = Read(manager.dir, 2, id)
	require.NoError(t, err)
	require.True(t, record.CleanupRequested)
	require.True(t, record.Settled)
	require.Equal(t, 1, barriers)
}

func TestBackendAckSurvivesUpperRollbackFailure(t *testing.T) {
	manager, id := newRetirementOperation(t, 2)
	upperFailure := errors.New("upper rollback failed")
	nativeCalls := 0
	cleanup := func(ctx context.Context, record Record) error {
		if !record.BackendSettled {
			nativeCalls++
			require.NoError(t, SetBackendSettled(ctx))
		}
		return upperFailure
	}
	require.ErrorIs(t, manager.Cancel(t.Context(), 2, id, cleanup), upperFailure)
	reopened, err := New(manager.dir, "boot")
	require.NoError(t, err)
	require.Len(t, reopened.RecoveryRecords(), 1)
	require.True(t, reopened.RecoveryRecords()[0].CleanupRequested)
	require.NoError(t, reopened.Cancel(t.Context(), 2, id, func(ctx context.Context, record Record) error {
		if !record.BackendSettled {
			nativeCalls++
			return errors.New("owning shim already retired")
		}
		return nil
	}))
	require.Equal(t, 1, nativeCalls)
}

func TestExitRetirementDoesNotWaitForItsOwnRollback(t *testing.T) {
	manager, id := newRetirementOperation(t, 2)
	acknowledged := make(chan struct{})
	publishedExit := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- manager.Cancel(t.Context(), 2, id, func(ctx context.Context, _ Record) error {
			if err := SetBackendSettled(ctx); err != nil {
				return err
			}
			close(acknowledged)
			<-publishedExit
			return nil
		})
	}()
	<-acknowledged
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	require.NoError(t, manager.RetireResource(ctx, "sandbox", func(context.Context, Record) error { t.Error("native retirement repeated"); return nil }))
	close(publishedExit)
	require.NoError(t, <-done)
}

func TestRetirementRejectsLateResourceBindingAfterReopen(t *testing.T) {
	manager, err := New(t.TempDir(), "boot")
	require.NoError(t, err)
	admitted := make(chan struct{})
	bind := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := manager.Run(t.Context(), 1, "late", "request", func(ctx context.Context) ([]byte, error) {
			close(admitted)
			<-bind
			return nil, SetResource(ctx, "sandbox", "podsandbox")
		})
		done <- err
	}()
	<-admitted
	require.NoError(t, manager.RetireResource(t.Context(), "sandbox", func(context.Context, Record) error { t.Fatal("unbound operation has no sandbox effects"); return nil }))
	close(bind)
	require.ErrorIs(t, <-done, ErrCanceled)
	reopened, err := New(manager.dir, "boot")
	require.NoError(t, err)
	_, err = reopened.Run(t.Context(), 1, "later", "request", func(ctx context.Context) ([]byte, error) { return nil, SetResource(ctx, "sandbox", "podsandbox") })
	require.ErrorIs(t, err, ErrCanceled)
	_, err = reopened.Run(t.Context(), 1, "independent", "request", func(ctx context.Context) ([]byte, error) {
		return nil, SetResource(ctx, "another-sandbox", "podsandbox")
	})
	require.NoError(t, err)
}

func TestRetirementRetainsOwnerWhileNativeWorkIsHeld(t *testing.T) {
	manager, err := New(t.TempDir(), "boot")
	require.NoError(t, err)
	entered := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := manager.Run(t.Context(), 1, "checkpoint", "request", func(ctx context.Context) ([]byte, error) {
			if err := SetResource(ctx, "sandbox", "podsandbox"); err != nil {
				return nil, err
			}
			return nil, Join(ctx, func(context.Context) error { close(entered); <-release; return nil })
		})
		done <- err
	}()
	<-entered
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, manager.RetireResource(ctx, "sandbox", func(context.Context, Record) error { t.Error("retired before admitted work joined"); return nil }), context.DeadlineExceeded)
	close(release)
	require.ErrorIs(t, <-done, context.Canceled)
	require.NoError(t, manager.RetireResource(t.Context(), "sandbox", func(context.Context, Record) error { return nil }))
	record, err := Read(manager.dir, 1, "checkpoint")
	require.NoError(t, err)
	require.True(t, record.BackendQuiesced)
	require.False(t, record.Settled)
}

func TestCancelIntentSurvivesQuiescenceAndRestart(t *testing.T) {
	manager, id := newRetirementOperation(t, 2)
	entered := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- manager.RetireResource(t.Context(), "sandbox", func(context.Context, Record) error { close(entered); <-release; return nil })
	}()
	<-entered
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, manager.Cancel(ctx, 2, id, func(context.Context, Record) error { t.Error("overlapped cleanup owners"); return nil }), context.DeadlineExceeded)
	close(release)
	require.NoError(t, <-done)
	reopened, err := New(manager.dir, "boot")
	require.NoError(t, err)
	require.Len(t, reopened.RecoveryRecords(), 1)
	record := reopened.RecoveryRecords()[0]
	require.True(t, record.BackendQuiesced)
	require.True(t, record.CleanupRequested)
	require.False(t, record.Settled)
	require.NoError(t, reopened.Cancel(t.Context(), 2, id, func(_ context.Context, record Record) error {
		require.True(t, record.BackendQuiesced)
		require.False(t, record.BackendSettled)
		return nil
	}))
}

func TestBackendAckWriteFailureRetainsCleanupOwnership(t *testing.T) {
	manager, id := newRetirementOperation(t, 2)
	nativeCalls, upperCleanup := 0, 0
	var restore func()
	err := manager.Cancel(t.Context(), 2, id, func(ctx context.Context, _ Record) error {
		nativeCalls++
		restore = blockStateWrites(t, manager.dir)
		if err := SetBackendSettled(ctx); err != nil {
			return err
		}
		upperCleanup++
		return nil
	})
	require.Error(t, err)
	require.Zero(t, upperCleanup)
	restore()
	require.NoError(t, manager.Cancel(t.Context(), 2, id, func(ctx context.Context, record Record) error {
		require.False(t, record.BackendSettled)
		nativeCalls++
		if err := SetBackendSettled(ctx); err != nil {
			return err
		}
		upperCleanup++
		return nil
	}))
	require.Equal(t, 2, nativeCalls)
	require.Equal(t, 1, upperCleanup)
}

func TestObservedRetirementTombstoneCannotAcknowledgeFailedPersistence(t *testing.T) {
	manager, _ := newRetirementOperation(t, 2)
	directory := filepath.Dir(manager.retirementPath("sandbox"))
	require.NoError(t, os.Mkdir(directory, 0700))
	require.NoError(t, os.WriteFile(manager.retirementPath("sandbox"), []byte(`"sandbox"`), 0600))
	// A rename can be visible even though its final sync failed. Reading it
	// must fence admission without turning that observation into a durable ack.
	require.ErrorIs(t, manager.resourceRetired("sandbox"), ErrCanceled)
	restore := blockStateWrites(t, directory)
	require.Error(t, manager.RetireResource(t.Context(), "sandbox", func(context.Context, Record) error { t.Fatal("acknowledged an unpersisted tombstone"); return nil }))
	restore()
	require.NoError(t, manager.RetireResource(t.Context(), "sandbox", func(context.Context, Record) error { return nil }))
}

func TestDestructiveCancelInterruptsQuiesceBeforeNativeAbort(t *testing.T) {
	manager, id := newRetirementOperation(t, 2)
	input := filepath.Join(t.TempDir(), "native-input")
	require.NoError(t, os.Mkdir(input, 0700))
	abort := make(chan struct{})
	var abortOnce sync.Once
	requestAbort := func() { abortOnce.Do(func() { close(abort) }) }
	readerDone := make(chan error, 1)
	readerFinished := make(chan struct{})
	go func() {
		defer close(readerFinished)
		<-abort
		readerDone <- os.WriteFile(filepath.Join(input, "last-native-write"), []byte("joined"), 0600)
	}()
	t.Cleanup(func() { requestAbort(); <-readerFinished })
	entered := make(chan struct{})
	quiesceDone := make(chan error, 1)
	quiesceFinished := make(chan struct{})
	quiesceCtx, cancelQuiesce := context.WithCancel(t.Context())
	t.Cleanup(func() { cancelQuiesce(); <-quiesceFinished })
	go func() {
		defer close(quiesceFinished)
		quiesceDone <- manager.Quiesce(quiesceCtx, 2, id, func(ctx context.Context, _ Record) error {
			close(entered)
			<-ctx.Done()
			return ctx.Err()
		})
	}()
	<-entered
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	err := manager.Cancel(ctx, 2, id, func(_ context.Context, record Record) error {
		require.True(t, record.CleanupRequested)
		require.False(t, record.BackendSettled, "an interrupted quiesce is not a native acknowledgment")
		requestAbort()
		require.NoError(t, <-readerDone, "native inputs must survive until the lower abort joins readers")
		return os.RemoveAll(input)
	})
	require.NoError(t, err)
	require.ErrorIs(t, <-quiesceDone, context.Canceled)
	_, err = os.Stat(input)
	require.True(t, os.IsNotExist(err))
	record, err := Read(manager.dir, 2, id)
	require.NoError(t, err)
	require.True(t, record.Settled)
}

func TestQuiescenceCannotSuppressDestructiveNativeCancellation(t *testing.T) {
	manager, id := newRetirementOperation(t, 2)
	require.NoError(t, manager.RetireResource(t.Context(), "sandbox", func(context.Context, Record) error { return nil }))
	reopened, err := New(manager.dir, "boot")
	require.NoError(t, err)
	calls := 0
	require.NoError(t, reopened.CancelResourceBackend(t.Context(), "sandbox", func(ctx context.Context, record Record) error {
		require.True(t, record.BackendQuiesced)
		require.False(t, record.BackendSettled)
		calls++
		return SetBackendSettled(ctx)
	}))
	record, err := Read(manager.dir, 2, id)
	require.NoError(t, err)
	require.True(t, record.BackendSettled)
	require.False(t, record.Settled, "ordinary stop retains upper cleanup ownership")
	reopened, err = New(manager.dir, "boot")
	require.NoError(t, err)
	require.Empty(t, reopened.RecoveryRecords())
	require.NoError(t, reopened.Cancel(t.Context(), 2, id, func(_ context.Context, record Record) error {
		require.True(t, record.BackendSettled)
		return nil
	}))
	require.Equal(t, 1, calls)
}

func TestOldQuiescenceKeyIsNotDestructiveProof(t *testing.T) {
	var record Record
	require.NoError(t, json.Unmarshal([]byte(`{"backendSettled":true}`), &record))
	require.False(t, record.BackendSettled)
	require.False(t, record.BackendQuiesced)
}

func TestOldCancellationSettlementCannotBypassNativeAcknowledgment(t *testing.T) {
	for _, effects := range []bool{false, true} {
		t.Run(map[bool]string{false: "no native dispatch", true: "effectful cancellation"}[effects], func(t *testing.T) {
			manager, id := newRetirementOperation(t, 2)
			path, err := key(2, id)
			require.NoError(t, err)
			path = filepath.Join(manager.dir, path)
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			var saved map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(data, &saved))
			saved["canceled"] = json.RawMessage("true")
			saved["cleanupRequested"] = json.RawMessage("true")
			saved["settled"] = json.RawMessage("true")
			saved["backendSettled"] = json.RawMessage("true")
			if !effects {
				delete(saved, "resourceID")
				delete(saved, "backend")
				delete(saved, "mayHaveEffects")
			}
			data, err = json.Marshal(saved)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(path, data, 0600))
			reopened, err := New(manager.dir, "boot")
			require.NoError(t, err)
			require.Equal(t, effects, reopened.HasResource("sandbox"), "unproven cancellation still owns its native sandbox")
			nativeCalls := 0
			require.NoError(t, reopened.Cancel(t.Context(), 2, id, func(ctx context.Context, record Record) error {
				require.False(t, record.BackendSettled)
				nativeCalls++
				return SetBackendSettled(ctx)
			}))
			if effects {
				require.Equal(t, 1, nativeCalls)
			} else {
				require.Zero(t, nativeCalls)
			}
		})
	}
}

func TestRemovedSandboxReleasesRetirementFile(t *testing.T) {
	m, err := New(t.TempDir(), "boot")
	require.NoError(t, err)
	for _, id := range []string{"live", "removed", "interrupted"} {
		require.NoError(t, m.RetireResource(t.Context(), id, nil))
	}
	require.NoError(t, m.ForgetRemovedResource("removed"))
	require.NoFileExists(t, m.retirementPath("removed"))
	require.NoError(t, m.PruneRetirements(func(id string) (bool, error) { return id == "live", nil }))
	require.NoFileExists(t, m.retirementPath("interrupted"))
	require.FileExists(t, m.retirementPath("live"))
	_, err = m.Run(t.Context(), 1, "late", "request", func(ctx context.Context) ([]byte, error) {
		return nil, BindCheckpoint(ctx, "removed", "podsandbox", func() error { return os.ErrNotExist })
	})
	require.ErrorIs(t, err, os.ErrNotExist)
}
