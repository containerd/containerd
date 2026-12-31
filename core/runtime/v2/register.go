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

package v2

import (
	"io"
	"sync"

	"github.com/containerd/containerd/api/runtime/task/v3"
)

// cache holds in-process shimless task service plugins keyed by
// protocol name.
var cache = sync.Map{}

// ShimPlugin is the task service interface implemented by shimless
// runtimes that run the task service in-process instead of a
// separate shim binary.
type ShimPlugin interface {
	task.TTRPCTaskService
	io.Closer
}

// RegisterShimPlugin registers an in-process task service plugin
// under the given protocol name.
func RegisterShimPlugin(name string, plugin ShimPlugin) {
	cache.Store(name, plugin)
}

// GetShimPlugin returns the in-process task service plugin
// registered under the given protocol name.
func GetShimPlugin(name string) (ShimPlugin, bool) {
	value, ok := cache.Load(name)
	if !ok {
		return nil, false
	}
	plugin, ok := value.(ShimPlugin)
	if !ok {
		return nil, false
	}
	return plugin, true
}
