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
	"sync/atomic"
	"time"
)

// States of container.IsStopSignaledWithTimeout.
const (
	// stopSignalUnsent means the stop signal was not sent.
	stopSignalUnsent uint32 = 0
	// stopSignalSent means the stop signal was sent.
	stopSignalSent uint32 = 1
	// stopSignalReserved means a request is about to send the stop signal.
	stopSignalReserved uint32 = 2
)

// stopSignalClaimInterval is how often a request waiting for the stop signal
// reservation of another request looks at the flag.
const stopSignalClaimInterval = 100 * time.Millisecond

// claimStopSignal is called by a request that did not get the reservation of
// the stop signal. While another request holds the reservation, it waits.
// It returns true if the reservation was given up and is now owned by the
// caller, who must send the signal. It returns false if the signal was sent,
// the container stopped or ctx ended.
func claimStopSignal(ctx context.Context, flag *uint32, stopped <-chan struct{}, interval time.Duration) bool {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		switch atomic.LoadUint32(flag) {
		case stopSignalSent:
			return false
		case stopSignalUnsent:
			if atomic.CompareAndSwapUint32(flag, stopSignalUnsent, stopSignalReserved) {
				return true
			}
		}
		select {
		case <-ctx.Done():
			return false
		case <-stopped:
			return false
		case <-ticker.C:
		}
	}
}
