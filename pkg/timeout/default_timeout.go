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

package timeout

import "time"

// DefaultTimeout is the initial timeout for keys without an explicit value.
// Callers that need the current value should use GetDefault, since SetDefault
// changes it at runtime. The value is reached through an atomic so that
// concurrent readers and writers do not race.
const DefaultTimeout = 1 * time.Second
