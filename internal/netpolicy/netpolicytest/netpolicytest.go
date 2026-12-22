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

package netpolicytest

import (
	"bytes"
	"context"
	"maps"
	"os"
	"slices"
	"sync"
	"testing"

	"github.com/containerd/log"
	"github.com/sirupsen/logrus"
)

// RunWithoutProxy unsets proxy environment variables so tests reach loopback
// servers directly, then runs m and returns its exit code.
func RunWithoutProxy(m *testing.M) int {
	for _, k := range []string{
		"HTTP_PROXY", "http_proxy",
		"HTTPS_PROXY", "https_proxy",
		"NO_PROXY", "no_proxy",
		"ALL_PROXY", "all_proxy",
	} {
		_ = os.Unsetenv(k)
	}
	return m.Run()
}

// MainWithoutProxy calls os.Exit(RunWithoutProxy(m)).
func MainWithoutProxy(m *testing.M) {
	os.Exit(RunWithoutProxy(m))
}

// LogCaptureHook records logrus entries and formatted log output in memory.
type LogCaptureHook struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	records []*logrus.Entry
}

// Write appends formatted log output to the buffer.
func (h *LogCaptureHook) Write(p []byte) (int, error) {
	h.mu.Lock()
	n, err := h.buf.Write(p)
	h.mu.Unlock()
	return n, err
}

// Levels returns all logrus levels.
func (h *LogCaptureHook) Levels() []logrus.Level {
	return logrus.AllLevels
}

// Fire copies and stores e.
func (h *LogCaptureHook) Fire(e *logrus.Entry) error {
	cp := *e
	cp.Data = maps.Clone(e.Data)
	h.mu.Lock()
	h.records = append(h.records, &cp)
	h.mu.Unlock()
	return nil
}

// Entries returns a shallow copy of the recorded log entries.
func (h *LogCaptureHook) Entries() []*logrus.Entry {
	h.mu.Lock()
	out := slices.Clone(h.records)
	h.mu.Unlock()
	return out
}

// Output returns the formatted log output written to h.
func (h *LogCaptureHook) Output() string {
	h.mu.Lock()
	out := h.buf.String()
	h.mu.Unlock()
	return out
}

// Reset clears recorded entries and formatted output.
func (h *LogCaptureHook) Reset() {
	h.mu.Lock()
	h.buf.Reset()
	h.records = nil
	h.mu.Unlock()
}

// NewCapturedLogContext returns a background context with a debug-level logger
// that writes entries and formatted output to the returned LogCaptureHook.
func NewCapturedLogContext() (context.Context, *LogCaptureHook) {
	return WithCapturedLog(context.Background())
}

// WithCapturedLog attaches a debug-level logger to base that writes entries
// and formatted output to the returned LogCaptureHook.
func WithCapturedLog(base context.Context) (context.Context, *LogCaptureHook) {
	hook := &LogCaptureHook{}
	logger := logrus.New()
	logger.SetLevel(logrus.DebugLevel)
	logger.SetOutput(hook)
	logger.AddHook(hook)
	return log.WithLogger(base, logrus.NewEntry(logger)), hook
}
