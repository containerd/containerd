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

package server

import (
	"context"
	"errors"

	"testing"
	"time"

	"github.com/containerd/containerd/v2/internal/cri/server/podoperation"

	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/errdefs"
	"github.com/stretchr/testify/require"
)

func TestCancelPodOperationFencesDelayedAdmission(t *testing.T) {
	c := newTestCRIService()
	c.config.RootDir = t.TempDir()
	t.Cleanup(c.stopPodOperationRecovery)
	ctx := checkpointAPIContext(t)
	const id = "checkpoint"
	require.NoError(t, c.cancelPodOperation(ctx, podoperation.Checkpoint, id))
	reopened := newTestCRIService()
	reopened.config.RootDir = c.config.RootDir
	t.Cleanup(reopened.stopPodOperationRecovery)
	m, err := reopened.podOperationManager(ctx)
	require.NoError(t, err)
	_, err = m.Run(ctx, podoperation.Checkpoint, id, "same namespace", func(context.Context) ([]byte, error) { t.Fatal("settled operation ran"); return nil, nil })
	require.ErrorIs(t, err, podoperation.ErrDuplicate)
	require.NoError(t, reopened.cancelPodOperation(ctx, podoperation.Checkpoint, id))
	other := namespaces.WithNamespace(ctx, "other")
	m, err = reopened.podOperationManager(other)
	require.NoError(t, err)
	_, err = m.Run(other, podoperation.Checkpoint, id, "other request", func(context.Context) ([]byte, error) { return nil, nil })
	require.NoError(t, err)
}

func TestCancelPodOperationRejectsInvalidRootsAndDeadlines(t *testing.T) {
	c := newTestCRIService()
	t.Cleanup(c.stopPodOperationRecovery)
	for _, root := range []string{"", "relative"} {
		c.config.RootDir = root
		err := c.cancelPodOperation(checkpointAPIContext(t), podoperation.Checkpoint, "checkpoint")
		require.ErrorContains(t, err, "absolute")
	}
	c.config.RootDir = t.TempDir()
	err := c.cancelPodOperation(context.Background(), podoperation.Checkpoint, "checkpoint")
	require.ErrorContains(t, err, "deadline")
}

func TestUncertainOperationCannotBeAcknowledgedOrRecovered(t *testing.T) {
	c := newTestCRIService()
	c.config.RootDir = t.TempDir()
	t.Cleanup(c.stopPodOperationRecovery)
	m, err := c.podOperationManager(context.Background())
	require.NoError(t, err)
	_, err = m.Run(context.Background(), 1, "checkpoint", "request", func(ctx context.Context) ([]byte, error) {
		return nil, podoperation.Join(ctx, func(context.Context) error { return errors.New("child transport lost") })
	})
	require.ErrorContains(t, err, "child transport lost")
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err = c.cancelPodOperation(ctx, podoperation.Checkpoint, "checkpoint")
	require.ErrorIs(t, err, podoperation.ErrUncertain)
	require.ErrorIs(t, c.podOperationRecoveryAllowed(ctx, podoperation.Checkpoint, "checkpoint"), podoperation.ErrUncertain)
}

func TestPodOperationsRejectNilRequestsBeforeEffects(t *testing.T) {
	c := newTestCRIService()
	t.Cleanup(c.stopPodOperationRecovery)
	_, err := c.CheckpointPod(checkpointAPIContext(t), nil)
	require.ErrorIs(t, err, errdefs.ErrInvalidArgument)
	require.Empty(t, c.sandboxStore.List())
	require.Empty(t, c.containerStore.List())
}
