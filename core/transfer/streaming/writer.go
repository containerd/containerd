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

package streaming

import (
	"context"
	"errors"
	"io"
	"sync/atomic"

	transferapi "github.com/containerd/containerd/api/types/transfer"
	"github.com/containerd/containerd/v2/core/streaming"
	"github.com/containerd/log"
	"github.com/containerd/typeurl/v2"
)

func WriteByteStream(ctx context.Context, stream streaming.Stream) io.WriteCloser {
	wbs := &writeByteStream{
		ctx:      ctx,
		stream:   stream,
		updated:  make(chan struct{}, 1),
		recvDone: make(chan struct{}),
	}
	go func() {
		defer close(wbs.recvDone)
		for {
			select {
			case <-ctx.Done():
				return
			default:
			}

			anyType, err := stream.Recv()
			if err != nil {
				if !errors.Is(err, io.EOF) && !errors.Is(err, context.Canceled) {
					log.G(ctx).WithError(err).Error("send byte stream ended without EOF")
				}
				return
			}
			i, err := typeurl.UnmarshalAny(anyType)
			if err != nil {
				log.G(ctx).WithError(err).Error("failed to unmarshal stream object")
				continue
			}
			switch v := i.(type) {
			case *transferapi.WindowUpdate:
				// Only positive credit is valid; a negative update would make the [:max] bound negative.
				if v.Update <= 0 {
					log.G(ctx).Warnf("ignoring non-positive window update: %d", v.Update)
					continue
				}
				wbs.addWindow(v.Update)
				select {
				case <-ctx.Done():
					return
				case wbs.updated <- struct{}{}:
				default:
					// Don't block if no writes are waiting
				}
			default:
				log.G(ctx).Errorf("unexpected stream object of type %T", i)
			}
		}
	}()

	return wbs
}

type writeByteStream struct {
	ctx       context.Context
	stream    streaming.Stream
	remaining atomic.Int64
	updated   chan struct{}
	// recvDone is closed when the receive goroutine exits; no credit arrives after that.
	recvDone chan struct{}
}

// addWindow adds update to remaining with a CAS loop, since Write subtracts concurrently.
func (wbs *writeByteStream) addWindow(update int32) {
	for {
		cur := wbs.remaining.Load()
		if wbs.remaining.CompareAndSwap(cur, addCredit(cur, update)) {
			return
		}
	}
}

func (wbs *writeByteStream) Write(p []byte) (n int, err error) {
	for len(p) > 0 {
		remaining := wbs.remaining.Load()
		if remaining == 0 {
			// Don't wait for window update since there are remaining
			select {
			case <-wbs.ctx.Done():
				// TODO: Send error message on stream before close to allow remote side to return error
				err = io.ErrShortWrite
				return
			case <-wbs.updated:
				continue
			case <-wbs.recvDone:
				// Credit can arrive just before the receive goroutine exits.
				if wbs.remaining.Load() > 0 {
					continue
				}
				err = io.ErrShortWrite
				return
			}
		}
		var max int32 = maxRead
		// Compare as int: int32(len(p)) wraps for a slice longer than MaxInt32.
		if int(max) > len(p) {
			max = int32(len(p))
		}
		if int64(max) > remaining {
			max = int32(remaining)
		}
		// TODO: continue
		// remaining = remaining - int32(n)

		data := &transferapi.Data{
			Data: p[:max],
		}
		var anyType typeurl.Any
		anyType, err = typeurl.MarshalAny(data)
		if err != nil {
			log.G(wbs.ctx).WithError(err).Errorf("failed to marshal data for send")
			// TODO: Send error message on stream before close to allow remote side to return error
			return
		}
		if err = wbs.stream.Send(anyType); err != nil {
			log.G(wbs.ctx).WithError(err).Errorf("send failed")
			return
		}
		n += int(max)
		p = p[max:]
		wbs.remaining.Add(-int64(max))
	}
	return
}

func (wbs *writeByteStream) Close() error {
	return wbs.stream.Close()
}
