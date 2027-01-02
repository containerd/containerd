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

package client

import (
	"bytes"
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	leasesapi "github.com/containerd/containerd/api/services/leases/v1"
	streamingapi "github.com/containerd/containerd/api/services/streaming/v1"
	transferapi "github.com/containerd/containerd/api/services/transfer/v1"
	transfertypes "github.com/containerd/containerd/api/types/transfer"
	"github.com/containerd/errdefs"
	"github.com/containerd/errdefs/pkg/errgrpc"
	"github.com/containerd/typeurl/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/containerd/containerd/v2/core/leases"
	"github.com/containerd/containerd/v2/core/transfer/archive"
	transferimage "github.com/containerd/containerd/v2/core/transfer/image"
)

func TestTransferExport(t *testing.T) {
	ended := []string{"create", "stream new", "transfer new", "delete new"}
	collected := []string{"create", "stream new", "transfer new", "collect new", "delete new"}

	for _, tc := range []struct {
		name     string
		daemon   *exportDaemon
		expected error
		calls    []string
	}{
		{name: "StreamClosed", daemon: &exportDaemon{closeStream: true}, calls: ended},
		{name: "StreamLeftOpen", daemon: &exportDaemon{}, calls: collected},
		{name: "StreamEndsAfterCollection", daemon: &exportDaemon{endAfterCollection: true}, calls: collected},
		{name: "CollectionFails", daemon: &exportDaemon{collectErr: errdefs.ErrUnavailable}, expected: errdefs.ErrUnavailable, calls: collected},
		{name: "TransferFails", daemon: &exportDaemon{transferErr: errdefs.ErrNotFound}, expected: errdefs.ErrNotFound, calls: ended},
		{name: "Canceled", daemon: &exportDaemon{cancelCaller: true}, expected: context.Canceled, calls: ended},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(leases.WithLease(t.Context(), "caller"), 30*time.Second)
			defer cancel()

			w := &exportWriter{}
			dest := archive.NewImageExportStream(w, "")
			tc.daemon.dest, tc.daemon.cancel = dest, cancel

			err := newExportClient(t, tc.daemon).Transfer(ctx, transferimage.NewStore("test"), dest)
			assert.ErrorIs(t, err, tc.expected)
			assert.Equal(t, tc.calls, tc.daemon.calls)
			if err == nil {
				assert.True(t, w.closed)
				assert.Equal(t, "archive", w.String())
			}
		})
	}
}

func TestTransferWithLease(t *testing.T) {
	d := &exportDaemon{}
	ctx := leases.WithLease(t.Context(), "caller")
	err := newExportClient(t, d).Transfer(ctx, transferimage.NewStore("test"), transferimage.NewStore("tag"))
	require.NoError(t, err)
	assert.Equal(t, []string{"transfer caller"}, d.calls)
}

func newExportClient(t *testing.T, d *exportDaemon) *Client {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	srv := grpc.NewServer()
	leasesapi.RegisterLeasesServer(srv, d)
	streamingapi.RegisterStreamingServer(srv, d)
	transferapi.RegisterTransferServer(srv, d)
	go srv.Serve(l)
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient(l.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	c, err := NewWithConn(conn)
	require.NoError(t, err)
	t.Cleanup(func() { c.Close() })
	return c
}

type exportWriter struct {
	bytes.Buffer
	closed bool
}

func (w *exportWriter) Close() error {
	w.closed = true
	return nil
}

// exportDaemon ends the stream of an export only in a collection, as older daemons do.
type exportDaemon struct {
	leasesapi.UnimplementedLeasesServer
	streamingapi.UnimplementedStreamingServer
	transferapi.UnimplementedTransferServer

	closeStream        bool
	endAfterCollection bool
	cancelCaller       bool
	transferErr        error
	collectErr         error

	dest   *archive.ImageExportStream
	cancel context.CancelFunc

	calls      []string
	stream     streamingapi.Streaming_StreamServer
	endStream  context.CancelFunc
	collection sync.Mutex
}

func (d *exportDaemon) Create(_ context.Context, r *leasesapi.CreateRequest) (*leasesapi.CreateResponse, error) {
	if r.Labels["containerd.io/gc.expire"] == "" {
		return nil, errors.New("lease does not expire")
	}
	d.calls = append(d.calls, "create")
	return &leasesapi.CreateResponse{Lease: &leasesapi.Lease{ID: "new"}}, nil
}

func (d *exportDaemon) Delete(ctx context.Context, r *leasesapi.DeleteRequest) (*emptypb.Empty, error) {
	d.collection.Lock()
	defer d.collection.Unlock()

	if !r.Sync {
		d.calls = append(d.calls, "delete "+r.ID)
		return &emptypb.Empty{}, nil
	}
	d.calls = append(d.calls, "collect "+r.ID)
	if d.endAfterCollection {
		time.AfterFunc(10*time.Millisecond, d.endStream)
	} else if d.collectErr == nil {
		d.endStream()
		<-ctx.Done()
	}
	return &emptypb.Empty{}, errgrpc.ToGRPC(d.collectErr)
}

func (d *exportDaemon) Stream(srv streamingapi.Streaming_StreamServer) error {
	if _, err := srv.Recv(); err != nil {
		return err
	}
	lease, _ := leases.FromContext(srv.Context())
	d.calls = append(d.calls, "stream "+lease)

	ctx, cancel := context.WithCancel(srv.Context())
	defer cancel()
	d.stream, d.endStream = srv, cancel
	if err := srv.Send(&anypb.Any{}); err != nil {
		return err
	}
	<-ctx.Done()
	return nil
}

func (d *exportDaemon) Transfer(ctx context.Context, _ *transferapi.TransferRequest) (*emptypb.Empty, error) {
	lease, _ := leases.FromContext(ctx)
	d.calls = append(d.calls, "transfer "+lease)
	if d.cancelCaller {
		d.cancel()
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if d.transferErr != nil || d.stream == nil {
		return &emptypb.Empty{}, errgrpc.ToGRPC(d.transferErr)
	}

	data, err := typeurl.MarshalAnyToProto(&transfertypes.Data{Data: []byte("archive")})
	if err != nil {
		return nil, err
	}
	if err := d.stream.Send(data); err != nil {
		return nil, err
	}
	if d.closeStream {
		d.endStream()
		d.dest.Wait(ctx)
	}
	return &emptypb.Empty{}, nil
}
