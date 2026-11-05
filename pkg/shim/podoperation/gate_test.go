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
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/containerd/errdefs"
	"github.com/stretchr/testify/require"
)

func TestGateArmsCallsAlreadyInFlight(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "admission")
	gate, err := NewGate(directory)
	require.NoError(t, err)
	ctx, finish, err := gate.Begin(t.Context())
	require.NoError(t, err)
	require.NoError(t, MarkDispatched(ctx))
	_, err = os.Stat(directory)
	require.True(t, os.IsNotExist(err), "ordinary calls must not create a persistent feature journal")
	require.NoError(t, gate.Arm())
	recovered, err := NewGate(directory)
	require.NoError(t, err)
	require.True(t, recovered.record.Uncertain, "restart cannot establish absence of an admitted worker")

	bounded, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, gate.FenceAndWait(bounded), context.Canceled)
	_, _, err = gate.Begin(t.Context())
	require.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
	require.NoError(t, finish(nil))
	require.NoError(t, gate.FenceAndWait(t.Context()))
	recovered, err = NewGate(directory)
	require.NoError(t, err)
	_, _, err = recovered.Begin(t.Context())
	require.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
	require.NoError(t, recovered.FenceAndWait(t.Context()))
}

func TestGateDistinguishesValidationFromAmbiguousNativeFailure(t *testing.T) {
	for _, test := range []struct {
		name                string
		dispatch, reconcile bool
		uncertain           bool
	}{
		{name: "validation"},
		{name: "dispatched", dispatch: true, uncertain: true},
		{name: "reconciled", dispatch: true, reconcile: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			directory := t.TempDir()
			gate, err := NewGate(directory)
			require.NoError(t, err)
			require.NoError(t, gate.Arm())
			nativeErr := errors.New("native failure")
			err = gate.Run(t.Context(), func(ctx context.Context) error {
				if test.dispatch {
					require.NoError(t, MarkDispatched(ctx))
				}
				if test.reconcile {
					MarkSettled(ctx)
				}
				return nativeErr
			})
			require.ErrorIs(t, err, nativeErr)
			require.Equal(t, test.uncertain, gate.record.Uncertain)
			recovered, err := NewGate(directory)
			require.NoError(t, err)
			err = recovered.FenceAndWait(t.Context())
			if test.uncertain {
				require.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestGateJoinsAdmittedCallsBeforeRetirement(t *testing.T) {
	gate, err := NewGate(t.TempDir())
	require.NoError(t, err)
	ctx, finish, err := gate.Begin(t.Context())
	require.NoError(t, err)
	require.NoError(t, MarkDispatched(ctx))
	bounded, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, gate.FenceAndWait(bounded), context.DeadlineExceeded)
	require.NoError(t, finish(nil))
	require.NoError(t, gate.FenceAndWait(t.Context()))
}

func TestGatePanicRetainsUncertaintyAndReleasesLocalWaiters(t *testing.T) {
	gate, err := NewGate(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, gate.Arm())
	require.Panics(t, func() {
		_ = gate.Run(t.Context(), func(context.Context) error { panic("lost owner") })
	})
	require.Empty(t, gate.active)
	require.ErrorIs(t, gate.FenceAndWait(t.Context()), errdefs.ErrFailedPrecondition)
}

func TestGateFailedArmCannotBeAcknowledgedWithoutPersistence(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "admission")
	gate, err := NewGate(directory)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(directory, []byte("not a directory"), 0600))
	require.Error(t, gate.Arm())
	require.False(t, gate.armedDurable)
	require.Error(t, gate.Arm())
	require.NoError(t, os.Remove(directory))
	require.NoError(t, gate.Arm())
	require.True(t, gate.armedDurable)
	require.NoError(t, gate.FenceAndWait(t.Context()))
}

func TestGateCanceledBeforeDispatchDoesNotLeaveNativeUncertainty(t *testing.T) {
	gate, err := NewGate(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, gate.Arm())
	ctx, cancel := context.WithCancel(t.Context())
	entered, finish, err := gate.Begin(ctx)
	require.NoError(t, err)
	cancel()
	require.ErrorIs(t, MarkDispatched(entered), context.Canceled)
	require.NoError(t, finish(context.Canceled))
	require.NoError(t, gate.FenceAndWait(t.Context()))
}

func TestGateReturnedContextCannotDispatchDelayedWork(t *testing.T) {
	gate, err := NewGate(t.TempDir())
	require.NoError(t, err)
	ctx, finish, err := gate.Begin(t.Context())
	require.NoError(t, err)
	require.NoError(t, finish(nil))
	require.ErrorIs(t, MarkDispatched(ctx), errdefs.ErrFailedPrecondition)
	require.NoError(t, gate.FenceAndWait(t.Context()))
}

func TestGateWaitingFenceRetriesFailedCompletionPersistence(t *testing.T) {
	root := t.TempDir()
	directory := filepath.Join(root, "admission")
	gate, err := NewGate(directory)
	require.NoError(t, err)
	require.NoError(t, gate.Arm())
	ctx, finish, err := gate.Begin(t.Context())
	require.NoError(t, err)
	require.NoError(t, MarkDispatched(ctx))
	waiter := make(chan error, 1)
	go func() { waiter <- gate.FenceAndWait(t.Context()) }()
	require.Eventually(t, func() bool {
		gate.mu.Lock()
		defer gate.mu.Unlock()
		return gate.record.Fenced && gate.armedDurable
	}, time.Second, time.Millisecond)
	require.NoError(t, os.Rename(directory, filepath.Join(root, "retained")))
	require.NoError(t, os.WriteFile(directory, []byte("blocked persistence"), 0600))
	require.Error(t, finish(nil))
	select {
	case err := <-waiter:
		require.Error(t, err, "joining memory alone must not acknowledge a failed completion write")
	case <-time.After(time.Second):
		t.Fatal("retirement waiter did not join")
	}
	require.NoError(t, os.Remove(directory))
	require.NoError(t, os.Rename(filepath.Join(root, "retained"), directory))
	require.NoError(t, gate.FenceAndWait(t.Context()))
	reopened, err := NewGate(directory)
	require.NoError(t, err)
	require.NoError(t, reopened.FenceAndWait(t.Context()))
}
