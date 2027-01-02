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
	"context"
	"fmt"
	"time"

	"github.com/containerd/containerd/v2/core/leases"
	"github.com/containerd/containerd/v2/core/streaming"
	streamproxy "github.com/containerd/containerd/v2/core/streaming/proxy"
	"github.com/containerd/containerd/v2/core/transfer"
	"github.com/containerd/containerd/v2/core/transfer/proxy"
	"github.com/containerd/containerd/v2/internal/cleanup"
)

// Transfer transfers src to dest using the transfer service. An archive that is
// exported to the client is complete and its writer closed when Transfer succeeds.
func (c *Client) Transfer(ctx context.Context, src any, dest any, opts ...transfer.Opt) error {
	if w, ok := dest.(streamWaiter); ok {
		return c.transferAndWait(ctx, src, w, opts...)
	}

	ctx, done, err := c.WithLease(ctx)
	if err != nil {
		return err
	}
	defer done(ctx)

	return proxy.NewTransferrer(c.conn, c.streamCreator()).Transfer(ctx, src, dest, opts...)
}

// streamEndDelay lets newer daemons end the stream without a garbage collection.
const streamEndDelay = 20 * time.Millisecond

func (c *Client) transferAndWait(ctx context.Context, src any, dest streamWaiter, opts ...transfer.Opt) error {
	// The stream may end only with its lease, so do not use the lease of the caller
	ls := c.LeasesService()
	l, err := ls.Create(ctx, leases.WithRandomID(), leases.WithExpiration(24*time.Hour))
	if err != nil {
		return err
	}
	defer cleanup.Do(ctx, func(ctx context.Context) {
		ls.Delete(ctx, l)
	})
	ctx = leases.WithLease(ctx, l.ID)

	if err := proxy.NewTransferrer(c.conn, c.streamCreator()).Transfer(ctx, src, dest, opts...); err != nil {
		return err
	}

	// Older daemons end the stream only when its lease is garbage collected
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	t := time.AfterFunc(streamEndDelay, func() {
		if err := ls.Delete(ctx, l, leases.SynchronousDelete); err != nil {
			cancel(fmt.Errorf("failed to delete lease of stream: %w", err))
		}
	})
	defer t.Stop()
	return dest.Wait(ctx)
}

func (c *Client) streamCreator() streaming.StreamCreator {
	return streamproxy.NewStreamCreator(c.conn)
}

type streamWaiter interface {
	Wait(context.Context) error
}
