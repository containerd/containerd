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
	"sync"
	"testing"
	"time"
)

func TestDefaultTimeoutDataRace(t *testing.T) {
	orig := GetDefault()
	defer SetDefault(orig)

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		for i := 0; i < 1000; i++ {
			SetDefault(2 * time.Second)
		}
	}()

	go func() {
		defer wg.Done()
		for i := 0; i < 1000; i++ {
			Get("no-such-key")
		}
	}()
	wg.Wait()
}

func TestGetFallsBackToDefaultTimeout(t *testing.T) {
	orig := GetDefault()
	defer SetDefault(orig)

	SetDefault(3 * time.Second)
	if got := Get("unset-key"); got != 3*time.Second {
		t.Fatalf("Get(unset-key) = %v, want 3s", got)
	}
	Set("explicit-key", 5*time.Second)
	if got := Get("explicit-key"); got != 5*time.Second {
		t.Fatalf("Get(explicit-key) = %v, want 5s", got)
	}
}
