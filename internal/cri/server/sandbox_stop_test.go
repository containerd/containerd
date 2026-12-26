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

	"github.com/containerd/errdefs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/containerd/containerd/v2/core/sandbox"
	sandboxstore "github.com/containerd/containerd/v2/internal/cri/store/sandbox"
)

func TestWaitSandboxStop(t *testing.T) {
	id := "test-id"
	for _, test := range []struct {
		desc      string
		state     sandboxstore.State
		cancel    bool
		timeout   time.Duration
		expectErr bool
	}{
		{
			desc:      "should return error if timeout exceeds",
			state:     sandboxstore.StateReady,
			timeout:   200 * time.Millisecond,
			expectErr: true,
		},
		{
			desc:      "should return error if context is cancelled",
			state:     sandboxstore.StateReady,
			timeout:   time.Hour,
			cancel:    true,
			expectErr: true,
		},
		{
			desc:      "should not return error if sandbox is stopped before timeout",
			state:     sandboxstore.StateNotReady,
			timeout:   time.Hour,
			expectErr: false,
		},
	} {
		t.Run(test.desc, func(t *testing.T) {
			c := newTestCRIService()
			sandbox := sandboxstore.NewSandbox(
				sandboxstore.Metadata{ID: id},
				sandboxstore.Status{State: test.state},
			)
			ctx := context.Background()
			if test.cancel {
				cancelledCtx, cancel := context.WithCancel(ctx)
				cancel()
				ctx = cancelledCtx
			}
			if test.timeout > 0 {
				timeoutCtx, cancel := context.WithTimeout(ctx, test.timeout)
				defer cancel()
				ctx = timeoutCtx
			}
			err := c.waitSandboxStop(ctx, sandbox)
			assert.Equal(t, test.expectErr, err != nil, test.desc)
		})
	}
}

// stopRecorder records the calls that end a sandbox.
type stopRecorder struct {
	fakeSandboxService
	calls       []string
	shutdownErr error
}

func (s *stopRecorder) StopSandbox(context.Context, string, string, ...sandbox.StopOpt) error {
	s.calls = append(s.calls, "stop")
	return nil
}

func (s *stopRecorder) ShutdownSandbox(context.Context, string, string) error {
	s.calls = append(s.calls, "shutdown")
	return s.shutdownErr
}

func TestStopPodSandboxShutdown(t *testing.T) {
	errShutdown := errors.New("shutdown failed")

	for _, test := range []struct {
		desc        string
		sandboxer   string
		state       sandboxstore.State
		shutdownErr error
		calls       []string
		err         error
	}{
		{
			desc:      "shuts down a ready sandbox after the stop",
			sandboxer: "shim",
			state:     sandboxstore.StateReady,
			calls:     []string{"stop", "shutdown"},
		},
		{
			desc:      "shuts down a sandbox that is already stopped",
			sandboxer: "shim",
			state:     sandboxstore.StateNotReady,
			calls:     []string{"shutdown"},
		},
		{
			desc:        "ignores a sandbox that is already shut down",
			sandboxer:   "shim",
			state:       sandboxstore.StateNotReady,
			shutdownErr: errdefs.ErrNotFound,
			calls:       []string{"shutdown"},
		},
		{
			desc:        "returns a shutdown error",
			sandboxer:   "shim",
			state:       sandboxstore.StateNotReady,
			shutdownErr: errShutdown,
			calls:       []string{"shutdown"},
			err:         errShutdown,
		},
		{
			desc:      "does not shut down a pause container sandbox",
			sandboxer: "podsandbox",
			state:     sandboxstore.StateReady,
			calls:     []string{"stop"},
		},
	} {
		t.Run(test.desc, func(t *testing.T) {
			sb := sandboxstore.NewSandbox(
				sandboxstore.Metadata{ID: "test-id"},
				sandboxstore.Status{State: test.state},
			)
			sb.Sandboxer = test.sandboxer
			svc := &stopRecorder{shutdownErr: test.shutdownErr}
			c := newTestCRIService()
			c.sandboxService = svc

			require.ErrorIs(t, c.stopPodSandbox(t.Context(), sb), test.err)
			assert.Equal(t, test.calls, svc.calls)
		})
	}
}
