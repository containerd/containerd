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

package daemon

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"
)

const (
	readyTimeout = 2 * time.Minute
	stopTimeout  = 5 * time.Minute
)

func Run(t testing.TB, cfg Config, probe Probe) *Daemon {
	t.Helper()

	d, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stopAndReport(t, d) })

	if err := d.Start(); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), readyTimeout)
	defer cancel()

	if err := d.WaitReady(ctx, probe); err != nil {
		t.Fatal(err)
	}
	return d
}

func stopAndReport(t testing.TB, d *Daemon) {
	ctx, cancel := context.WithTimeout(context.Background(), stopTimeout)
	defer cancel()

	if err := d.Stop(ctx); err != nil && !errors.Is(err, ErrNotRunning) {
		t.Error(err)
	}
	if t.Failed() {
		dumpLog(t, d.LogPath())
	}
}

func dumpLog(t testing.TB, path string) {
	data, err := os.ReadFile(path)
	if err != nil {
		t.Logf("failed to read containerd log: %v", err)
		return
	}
	t.Logf("containerd log (%s):\n%s", path, data)
}
