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

package proxy

import (
	"context"
	"errors"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"github.com/containerd/errdefs"
	"github.com/containerd/errdefs/pkg/errgrpc"
	"github.com/containerd/typeurl/v2"
	"google.golang.org/protobuf/types/known/emptypb"

	transferapi "github.com/containerd/containerd/api/services/transfer/v1"
	transfertypes "github.com/containerd/containerd/api/types/transfer"
	"github.com/containerd/containerd/v2/core/streaming"
	"github.com/containerd/containerd/v2/core/transfer"
)

func TestTransferWait(t *testing.T) {
	writeErr := errors.New("write failed")
	reply := func(err error) transferFunc {
		return func(context.Context) error { return err }
	}
	block := func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}

	for _, tc := range []struct {
		name     string
		service  transferFunc
		writeErr error
		canceled bool
		expected error
	}{
		{name: "Success", service: reply(nil)},
		{name: "RequestFails", service: reply(errdefs.ErrNotFound), expected: errdefs.ErrNotFound},
		{name: "WriteFails", service: block, writeErr: writeErr, expected: writeErr},
		{name: "Canceled", service: block, canceled: true, expected: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancelCause(t.Context())
				defer cancel(nil)
				if tc.canceled {
					cancel(errors.New("interrupted"))
				}

				dst := &testDestination{err: tc.writeErr}
				err := NewTransferrer(tc.service, nil).Transfer(ctx, &emptypb.Empty{}, dst)
				if !errors.Is(err, tc.expected) {
					t.Errorf("unexpected error: %v, expected: %v", err, tc.expected)
				}
				if !dst.returned {
					t.Error("destination is still in use")
				}
			})
		})
	}
}

func TestTransferProgressAfterReply(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var event string
		progress := transfer.WithProgress(func(p transfer.Progress) { event = p.Event })
		stream := &testStream{recv: make(chan typeurl.Any)}
		service := transferFunc(func(context.Context) error { return nil })
		if err := NewTransferrer(service, stream).Transfer(t.Context(), &emptypb.Empty{}, &testDestination{}, progress); err != nil {
			t.Fatal(err)
		}

		a, err := typeurl.MarshalAny(&transfertypes.Progress{Event: "exported"})
		if err != nil {
			t.Fatal(err)
		}
		stream.recv <- a
		close(stream.recv)
		synctest.Wait()
		if event != "exported" {
			t.Errorf("unexpected progress event: %q", event)
		}
	})
}

type transferFunc func(context.Context) error

func (f transferFunc) Transfer(ctx context.Context, _ *transferapi.TransferRequest) (*emptypb.Empty, error) {
	return &emptypb.Empty{}, errgrpc.ToGRPC(f(ctx))
}

// testDestination returns late to catch a transfer that does not wait for it.
type testDestination struct {
	err      error
	returned bool
}

func (d *testDestination) MarshalAny(context.Context, streaming.StreamCreator) (typeurl.Any, error) {
	return typeurl.MarshalAny(&emptypb.Empty{})
}

func (d *testDestination) Wait(ctx context.Context) error {
	err := d.err
	if err == nil {
		<-ctx.Done()
		err = ctx.Err()
	}
	time.Sleep(time.Second)
	d.returned = true
	return err
}

// testStream ends with the context of Create, as a gRPC stream does.
type testStream struct {
	ctx  context.Context
	recv chan typeurl.Any
}

func (s *testStream) Create(ctx context.Context, _ string) (streaming.Stream, error) {
	s.ctx = ctx
	return s, nil
}

func (s *testStream) Send(typeurl.Any) error {
	return nil
}

func (s *testStream) Recv() (typeurl.Any, error) {
	select {
	case a, ok := <-s.recv:
		if !ok {
			return nil, io.EOF
		}
		return a, nil
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
}

func (s *testStream) Close() error {
	return nil
}
