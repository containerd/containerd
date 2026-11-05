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
	"testing"
	"time"

	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/errdefs"
	"github.com/containerd/ttrpc"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/metadata"
)

func TestFenceWaitsForAdmittedNativeWork(t *testing.T) {
	directory := t.TempDir()
	manager, err := NewManager(directory)
	require.NoError(t, err)
	operation := Operation{Kind: Checkpoint, ID: "capture"}
	caller, cancel := context.WithCancel(t.Context())
	native, finish, err := manager.Begin(caller, operation, "container", "checkpoint")
	require.NoError(t, err)
	cancel()
	require.NoError(t, native.Err(), "canceling a request cannot orphan the native worker")
	bounded, stop := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer stop()
	_, err = manager.FenceAndWait(bounded, operation)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	fenced, active, uncertain := manager.Status(operation)
	require.True(t, fenced)
	require.True(t, active)
	require.False(t, uncertain)
	require.NoError(t, finish(nil))
	targets, err := manager.FenceAndWait(t.Context(), operation)
	require.NoError(t, err)
	require.Equal(t, []string{"container"}, targets)
	_, _, err = manager.Begin(t.Context(), operation, "container", "pause")
	require.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
	recovered, err := NewManager(directory)
	require.NoError(t, err)
	_, _, err = recovered.Begin(t.Context(), operation, "another-container", "checkpoint")
	require.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
}

func TestUnknownCancellationFencesDelayedCreate(t *testing.T) {
	directory := t.TempDir()
	manager, err := NewManager(directory)
	require.NoError(t, err)
	operation := Operation{Kind: Restore, ID: "not-yet-delivered"}
	targets, err := manager.FenceAndWait(t.Context(), operation)
	require.NoError(t, err)
	require.Empty(t, targets)
	recovered, err := NewManager(directory)
	require.NoError(t, err)
	_, _, err = recovered.Begin(t.Context(), operation, "late-container", "create")
	require.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
}

func TestInterruptedNativeWorkRetainsUncertainty(t *testing.T) {
	for _, state := range []string{"active at restart", "native failure"} {
		t.Run(state, func(t *testing.T) {
			directory := t.TempDir()
			manager, err := NewManager(directory)
			require.NoError(t, err)
			operation := Operation{Kind: Restore, ID: "restore"}
			_, finish, err := manager.Begin(t.Context(), operation, "container", "start")
			require.NoError(t, err)
			if state == "native failure" {
				require.NoError(t, finish(errors.New("runtime stopped before confirming CRIU completion")))
			}
			recovered, err := NewManager(directory)
			require.NoError(t, err)
			_, err = recovered.FenceAndWait(t.Context(), operation)
			require.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
			_, active, uncertain := recovered.Status(operation)
			require.False(t, active)
			require.True(t, uncertain)
		})
	}
}

func TestRestoreBindingSurvivesPreparationAndRejectsReplacement(t *testing.T) {
	directory := t.TempDir()
	manager, err := NewManager(directory)
	require.NoError(t, err)
	operation := Operation{Kind: Restore, ID: "restore"}
	_, finish, err := manager.Begin(t.Context(), operation, "container", "create")
	require.NoError(t, err)
	require.NoError(t, finish(nil))
	recovered, err := NewManager(directory)
	require.NoError(t, err)
	owner, ok := recovered.Owner("container")
	require.True(t, ok)
	require.Equal(t, operation, owner)
	_, _, err = recovered.Begin(t.Context(), Operation{Kind: Restore, ID: "replacement"}, "container", "start")
	require.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
	_, finish, err = recovered.Begin(t.Context(), operation, "container", "start")
	require.NoError(t, err)
	require.NoError(t, finish(nil))
	_, _, err = recovered.Begin(t.Context(), operation, "container", "start")
	require.ErrorIs(t, err, errdefs.ErrAlreadyExists)
}

func TestMetadataForwardingPreservesIdentityAndNamespace(t *testing.T) {
	ctx := namespaces.WithNamespace(t.Context(), "testing")
	ctx = With(ctx, Restore, "operation")
	outgoing, _ := metadata.FromOutgoingContext(ctx)
	ctx = metadata.NewIncomingContext(namespaces.WithNamespace(t.Context(), "testing"), outgoing)
	forwarded, err := Forward(ctx)
	require.NoError(t, err)
	operation, ok, err := FromContext(forwarded)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, Operation{Kind: Restore, ID: "operation"}, operation)
	original := With(namespaces.WithNamespace(t.Context(), "testing"), Restore, "operation")
	md, _ := ttrpc.GetMetadata(original)
	require.Equal(t, []string{"testing"}, md[namespaces.TTRPCHeader])
	forwardedMetadata, _ := ttrpc.GetMetadata(forwarded)
	require.Equal(t, []string{"testing"}, forwardedMetadata[namespaces.TTRPCHeader])
	incoming := metadata.NewIncomingContext(original, metadata.Pairs(idHeader, "different", kindHeader, Restore))
	_, _, err = FromContext(incoming)
	require.ErrorIs(t, err, errdefs.ErrInvalidArgument)
	repeated := metadata.NewIncomingContext(t.Context(), metadata.Pairs(idHeader, "operation", idHeader, "operation", kindHeader, Restore))
	_, _, err = FromContext(repeated)
	require.ErrorIs(t, err, errdefs.ErrInvalidArgument)
}

func TestSettledCancellationDoesNotRepeatRecovery(t *testing.T) {
	directory := t.TempDir()
	manager, err := NewManager(directory)
	require.NoError(t, err)
	operation := Operation{Kind: Checkpoint, ID: "capture"}
	_, finish, err := manager.Begin(t.Context(), operation, "container", "pause")
	require.NoError(t, err)
	require.NoError(t, finish(nil))
	targets, err := manager.FenceAndWait(t.Context(), operation)
	require.NoError(t, err)
	require.Equal(t, []string{"container"}, targets)
	require.NoError(t, manager.Settle(operation))
	recovered, err := NewManager(directory)
	require.NoError(t, err)
	targets, err = recovered.FenceAndWait(t.Context(), operation)
	require.NoError(t, err)
	require.Empty(t, targets, "an old cancellation cannot resume a later checkpoint's paused tasks")
	_, _, err = recovered.Begin(t.Context(), operation, "container", "checkpoint")
	require.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
}

func TestSandboxBindingIsImmutableAcrossRestart(t *testing.T) {
	directory := t.TempDir()
	manager, err := NewManager(directory)
	require.NoError(t, err)
	operation := Operation{Kind: Restore, ID: "restore"}
	require.NoError(t, manager.Bind(operation, "destination"))
	recovered, err := NewManager(directory)
	require.NoError(t, err)
	require.ErrorIs(t, recovered.Bind(operation, "unrelated-sandbox"), errdefs.ErrFailedPrecondition)
	fenced, _, _ := recovered.Status(operation)
	require.False(t, fenced, "a wrong-target cancellation must be rejected before fencing")
	require.NoError(t, recovered.Bind(operation, "destination"))
}

func TestControllerRecoveryStillRequiresLowerCompletion(t *testing.T) {
	directory := t.TempDir()
	manager, err := NewManager(directory)
	require.NoError(t, err)
	operation := Operation{Kind: Restore, ID: "restore"}
	_, _, err = manager.Begin(t.Context(), operation, "sandbox", "restore")
	require.NoError(t, err)
	recovered, err := NewManager(directory)
	require.NoError(t, err)
	_, err = recovered.FenceAndWait(t.Context(), operation)
	require.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
	targets, uncertain, err := recovered.FenceAndWaitForRecovery(t.Context(), operation)
	require.NoError(t, err)
	require.True(t, uncertain)
	require.Equal(t, []string{"sandbox"}, targets)
	require.ErrorIs(t, recovered.Settle(operation), errdefs.ErrFailedPrecondition, "strict runtime settlement cannot erase interrupted work")
	require.NoError(t, recovered.SettleAfterRecovery(operation))
	settled, err := NewManager(directory)
	require.NoError(t, err)
	targets, err = settled.FenceAndWait(t.Context(), operation)
	require.NoError(t, err)
	require.Empty(t, targets)
	_, _, err = settled.Begin(t.Context(), operation, "sandbox", "start")
	require.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
}

func TestFenceDoesNotWaitForNativeWork(t *testing.T) {
	manager, err := NewManager(t.TempDir())
	require.NoError(t, err)
	operation := Operation{Kind: Restore, ID: "restore"}
	_, finish, err := manager.Begin(t.Context(), operation, "sandbox", "restore")
	require.NoError(t, err)
	targets, settled, err := manager.Fence(operation)
	require.NoError(t, err)
	require.False(t, settled)
	require.Equal(t, []string{"sandbox"}, targets)
	fenced, active, _ := manager.Status(operation)
	require.True(t, fenced)
	require.True(t, active, "fencing must not join the work that lower abort needs to stop")
	_, _, err = manager.Begin(t.Context(), operation, "late-container", "create")
	require.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
	require.NoError(t, finish(nil))
}

func TestReloadRejectsIncompleteOperationRecords(t *testing.T) {
	for _, field := range []string{"steps", "targets"} {
		for _, mutation := range []string{"missing", "null"} {
			t.Run(field+"/"+mutation, func(t *testing.T) {
				directory := t.TempDir()
				manager, err := NewManager(directory)
				require.NoError(t, err)
				operation := Operation{Kind: Restore, ID: "restore"}
				require.NoError(t, manager.Bind(operation, "sandbox"))
				path := filepath.Join(directory, manager.filename(operation))
				data, err := os.ReadFile(path)
				require.NoError(t, err)
				var record map[string]any
				require.NoError(t, json.Unmarshal(data, &record))
				if mutation == "missing" {
					delete(record, field)
				} else {
					record[field] = nil
				}
				data, err = json.Marshal(record)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(path, data, 0600))
				_, err = NewManager(directory)
				require.ErrorContains(t, err, "missing steps or targets")
			})
		}
	}
}

func TestNormalResumeReleasesSourcePauseOwnership(t *testing.T) {
	directory := t.TempDir()
	manager, err := NewManager(directory)
	require.NoError(t, err)
	operation := Operation{Kind: Checkpoint, ID: "capture"}
	_, finish, err := manager.Begin(t.Context(), operation, "container", "pause")
	require.NoError(t, err)
	require.NoError(t, finish(nil))
	require.Equal(t, []string{"container"}, manager.PausedTargets(operation))
	release, err := manager.BeginPauseRelease("container")
	require.NoError(t, err)
	require.NoError(t, release(nil))
	recovered, err := NewManager(directory)
	require.NoError(t, err)
	_, err = recovered.FenceAndWait(t.Context(), operation)
	require.NoError(t, err)
	require.Empty(t, recovered.PausedTargets(operation), "first late cancellation must not resume a later independent pause")
}

func TestQuiescenceRetainsTargetsForLaterCancellation(t *testing.T) {
	directory := t.TempDir()
	manager, err := NewManager(directory)
	require.NoError(t, err)
	operation := Operation{Kind: Restore, ID: "restore"}
	_, finish, err := manager.Begin(t.Context(), operation, "container", "create")
	require.NoError(t, err)
	_, _, err = manager.Fence(operation)
	require.NoError(t, err)
	require.ErrorIs(t, manager.Quiesce(operation), errdefs.ErrFailedPrecondition)
	require.NoError(t, finish(nil))
	require.NoError(t, manager.Quiesce(operation))
	require.True(t, manager.IsQuiesced(operation))

	reopened, err := NewManager(directory)
	require.NoError(t, err)
	require.True(t, reopened.IsQuiesced(operation))
	targets, settled, err := reopened.Fence(operation)
	require.NoError(t, err)
	require.False(t, settled, "quiescence must not bypass later task cleanup")
	require.Equal(t, []string{"container"}, targets)
	_, _, err = reopened.Begin(t.Context(), operation, "container", "start")
	require.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
	require.NoError(t, reopened.Settle(operation))
	targets, settled, err = reopened.Fence(operation)
	require.NoError(t, err)
	require.True(t, settled)
	require.Empty(t, targets)
}

func TestQuiescenceRequiresJoinedWorkOrAuthoritativeRecovery(t *testing.T) {
	manager, err := NewManager(t.TempDir())
	require.NoError(t, err)
	operation := Operation{Kind: Restore, ID: "restore"}
	_, finish, err := manager.Begin(t.Context(), operation, "container", "create")
	require.NoError(t, err)
	require.NoError(t, finish(errors.New("lost native reply")))
	_, _, err = manager.Fence(operation)
	require.NoError(t, err)
	require.ErrorIs(t, manager.Quiesce(operation), errdefs.ErrFailedPrecondition)
	require.False(t, manager.IsQuiesced(operation))
	require.NoError(t, manager.QuiesceAfterRecovery(operation))
	require.True(t, manager.IsQuiesced(operation))
	targets, settled, err := manager.Fence(operation)
	require.NoError(t, err)
	require.False(t, settled)
	require.Equal(t, []string{"container"}, targets)
}

func TestTargetRetirementFencesDelayedCreateAcrossRestart(t *testing.T) {
	directory := t.TempDir()
	manager, err := NewManager(directory)
	require.NoError(t, err)
	operation := Operation{Kind: Restore, ID: "restore"}
	require.NoError(t, manager.RetireTargetAndWait(t.Context(), operation, "removed-container"))
	owner, ok := manager.Owner("removed-container")
	require.True(t, ok)
	require.Equal(t, operation, owner)

	reopened, err := NewManager(directory)
	require.NoError(t, err)
	for _, step := range []string{"create", "start", "restore"} {
		_, _, err := reopened.Begin(t.Context(), operation, "removed-container", step)
		require.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
	}
	other := Operation{Kind: Restore, ID: "other-restore"}
	_, _, err = reopened.Begin(t.Context(), other, "removed-container", "create")
	require.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
	require.ErrorIs(t, reopened.RetireTargetAndWait(t.Context(), other, "removed-container"), errdefs.ErrFailedPrecondition)
	_, finish, err := reopened.Begin(t.Context(), operation, "sibling", "create")
	require.NoError(t, err)
	require.NoError(t, finish(nil))
	require.NoError(t, reopened.RetireTargetAndWait(t.Context(), operation, "removed-container"))
}

func TestTargetRetirementJoinsOnlyItsContainer(t *testing.T) {
	manager, err := NewManager(t.TempDir())
	require.NoError(t, err)
	operation := Operation{Kind: Restore, ID: "restore"}
	_, finishTarget, err := manager.Begin(t.Context(), operation, "target", "create")
	require.NoError(t, err)
	_, finishSibling, err := manager.Begin(t.Context(), operation, "sibling", "create")
	require.NoError(t, err)
	retired := make(chan error, 1)
	go func() {
		retired <- manager.RetireTargetAndWait(t.Context(), operation, "target")
	}()
	require.Eventually(t, func() bool {
		manager.mu.Lock()
		defer manager.mu.Unlock()
		return manager.entries[operation].RetiredTargets["target"]
	}, time.Second, time.Millisecond)
	select {
	case err := <-retired:
		t.Fatalf("retirement returned before target Create joined: %v", err)
	default:
	}
	_, _, err = manager.Begin(t.Context(), operation, "target", "start")
	require.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
	require.NoError(t, finishTarget(nil))
	select {
	case err := <-retired:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("retirement waited for the unrelated container")
	}
	require.NoError(t, finishSibling(nil))
	_, finish, err := manager.Begin(t.Context(), operation, "sibling", "start")
	require.NoError(t, err)
	require.NoError(t, finish(nil))
	fenced, _, _ := manager.Status(operation)
	require.False(t, fenced, "removing one container cannot retire the whole Pod")
}

func TestTargetRetirementDeadlineRetainsFence(t *testing.T) {
	manager, err := NewManager(t.TempDir())
	require.NoError(t, err)
	operation := Operation{Kind: Restore, ID: "restore"}
	_, finish, err := manager.Begin(t.Context(), operation, "target", "create")
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, manager.RetireTargetAndWait(ctx, operation, "target"), context.DeadlineExceeded)
	_, _, err = manager.Begin(t.Context(), operation, "target", "start")
	require.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
	require.NoError(t, finish(nil))
	require.NoError(t, manager.RetireTargetAndWait(t.Context(), operation, "target"))
}

func TestTargetRetirementRejectsUnconfirmedWork(t *testing.T) {
	for _, interrupted := range []bool{false, true} {
		t.Run(map[bool]string{false: "native error", true: "shim restart"}[interrupted], func(t *testing.T) {
			directory := t.TempDir()
			manager, err := NewManager(directory)
			require.NoError(t, err)
			operation := Operation{Kind: Restore, ID: "restore"}
			_, finish, err := manager.Begin(t.Context(), operation, "target", "create")
			require.NoError(t, err)
			if interrupted {
				manager, err = NewManager(directory)
				require.NoError(t, err)
			} else {
				require.NoError(t, finish(errors.New("native completion not confirmed")))
			}
			require.ErrorIs(t, manager.RetireTargetAndWait(t.Context(), operation, "target"), errdefs.ErrFailedPrecondition)
		})
	}
}

func TestTargetRetirementRetriesFencePersistence(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "journal")
	manager, err := NewManager(directory)
	require.NoError(t, err)
	operation := Operation{Kind: Restore, ID: "restore"}
	require.NoError(t, os.Rename(directory, directory+"-saved"))
	require.NoError(t, os.WriteFile(directory, nil, 0600))
	require.Error(t, manager.RetireTargetAndWait(t.Context(), operation, "target"))
	_, _, err = manager.Begin(t.Context(), operation, "target", "create")
	require.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
	require.NoError(t, os.Remove(directory))
	require.NoError(t, os.Rename(directory+"-saved", directory))
	require.NoError(t, manager.RetireTargetAndWait(t.Context(), operation, "target"))
	reopened, err := NewManager(directory)
	require.NoError(t, err)
	_, _, err = reopened.Begin(t.Context(), operation, "target", "create")
	require.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
}

func TestReloadRejectsInvalidRetiredTargets(t *testing.T) {
	for _, retired := range []map[string]bool{{"unknown": true}, {"target": false}} {
		directory := t.TempDir()
		manager, err := NewManager(directory)
		require.NoError(t, err)
		operation := Operation{Kind: Restore, ID: "restore"}
		require.NoError(t, manager.RetireTargetAndWait(t.Context(), operation, "target"))
		manager.entries[operation].RetiredTargets = retired
		require.NoError(t, manager.persist(manager.entries[operation]))
		_, err = NewManager(directory)
		require.ErrorContains(t, err, "invalid retired target")
	}
}
