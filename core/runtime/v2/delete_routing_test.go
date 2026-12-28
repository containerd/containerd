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
	"os"
	"path/filepath"
	"testing"

	"github.com/containerd/containerd/v2/core/containers"
)

const testSandboxMarkerMode = 0o600

// The full delete-time predicate: a task keeps shared-shim deletion only when
// its container record carries a sandbox id AND its bundle records the actual
// join (the sandbox member file only shared-shim joins write).

// A legacy direct-CRI VM restore runs on its own shim: its record keeps the
// CRI-assigned SandboxID but its bundle never receives the member file, so
// deleting it must run standalone (waitShutdown) or the shim is orphaned.
func TestBypassedRestoreDeletesAsStandalone(t *testing.T) {
	base := t.TempDir()
	if deleteRouting(&containers.Container{SandboxID: "sbx"}, base) {
		t.Fatal("a task whose bundle has no sandbox member file must delete as standalone (waitShutdown)")
	}
}

// A container that genuinely joined a shared sandbox shim has both signals and
// must keep sandboxed deletion semantics.
func TestJoinedTaskDeletesAsSandboxed(t *testing.T) {
	base := t.TempDir()
	if err := os.WriteFile(filepath.Join(base, "sandbox"), []byte("sbx"), testSandboxMarkerMode); err != nil {
		t.Fatal(err)
	}
	if !deleteRouting(&containers.Container{SandboxID: "sbx"}, base) {
		t.Fatal("a task whose bundle carries the sandbox member file must keep sandboxed delete routing")
	}
}

// A record without a sandbox id is an ordinary standalone task regardless of
// bundle contents.
func TestNoSandboxRecordDeletesAsStandalone(t *testing.T) {
	base := t.TempDir()
	if err := os.WriteFile(filepath.Join(base, "sandbox"), []byte("sbx"), testSandboxMarkerMode); err != nil {
		t.Fatal(err)
	}
	if deleteRouting(&containers.Container{}, base) {
		t.Fatal("a record without SandboxID must delete as standalone even with a member file present")
	}
}

// An empty sandbox member file records no membership either: the member file
// is written with the joined sandbox id.
func TestEmptySandboxMemberFileDeletesAsStandalone(t *testing.T) {
	base := t.TempDir()
	if err := os.WriteFile(filepath.Join(base, "sandbox"), []byte(""), testSandboxMarkerMode); err != nil {
		t.Fatal(err)
	}
	if deleteRouting(&containers.Container{SandboxID: "sbx"}, base) {
		t.Fatal("an empty sandbox member file must delete as standalone")
	}
}
