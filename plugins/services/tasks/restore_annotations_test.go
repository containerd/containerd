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

package tasks

import (
	"testing"

	"github.com/containerd/containerd/v2/core/runtime"
	"github.com/containerd/errdefs"
)

func TestParseRestoreAnnotations(t *testing.T) {
	phase, deferStart, err := parseRestoreAnnotations(map[string]string{
		"RestoreFromPath":                   "/trusted/restore",
		"io.containerd.restore.phase":       "sandbox",
		"io.containerd.restore.defer-start": "true",
	})
	if err != nil {
		t.Fatal(err)
	}
	if phase != runtime.RestorePhaseSandbox || !deferStart {
		t.Fatalf("got phase=%q deferStart=%v", phase, deferStart)
	}
}

func TestParseRestoreAnnotationsRejectsInvalidValues(t *testing.T) {
	for _, annotations := range []map[string]string{
		{"RestoreFromPath": "/trusted/restore", "io.containerd.restore.phase": "invalid", "io.containerd.restore.defer-start": "true"},
		{"RestoreFromPath": "/trusted/restore", "io.containerd.restore.phase": "sandbox", "io.containerd.restore.defer-start": "invalid"},
		{"io.containerd.restore.phase": "sandbox", "io.containerd.restore.defer-start": "true"},
	} {
		if _, _, err := parseRestoreAnnotations(annotations); !errdefs.IsInvalidArgument(err) {
			t.Fatalf("error = %v, want invalid argument", err)
		}
	}
}
