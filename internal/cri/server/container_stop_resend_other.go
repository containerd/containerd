//go:build !linux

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
	"syscall"
	"time"
)

// stopSignalWaitWindow is only used on Linux, where the init process of a PID
// namespace discards a signal sent before it has a disposition for it.
const stopSignalWaitWindow = 5 * time.Second

// sendStopSignal sends the stop signal at once. The process state is not
// inspected on this platform.
func sendStopSignal(ctx context.Context, _ uint32, _ syscall.Signal, kill func(context.Context) error, _ func(), _ time.Duration) error {
	return kill(ctx)
}
