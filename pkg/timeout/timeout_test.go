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

import (
	"context"
	"testing"
	"time"
)

func TestWithContextNonPositiveTimeout(t *testing.T) {
	for _, tc := range []struct {
		name string
		key  string
		dur  time.Duration
	}{
		{name: "zero", key: "io.containerd.timeout.test.zero", dur: 0},
		{name: "negative", key: "io.containerd.timeout.test.negative", dur: -5 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			Set(tc.key, tc.dur)
			ctx, cancel := WithContext(context.Background(), tc.key)
			defer cancel()
			if err := ctx.Err(); err != nil {
				t.Fatalf("expected active context for %s (%v), got %v", tc.key, tc.dur, err)
			}
			if _, hasDeadline := ctx.Deadline(); hasDeadline {
				t.Fatalf("expected no deadline for non-positive timeout %v", tc.dur)
			}
		})
	}
}
