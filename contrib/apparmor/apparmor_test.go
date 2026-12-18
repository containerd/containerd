//go:build linux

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

package apparmor

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"

	pkgapparmor "github.com/containerd/containerd/v2/pkg/apparmor"
	"github.com/containerd/containerd/v2/pkg/testutil"
)

func TestDumpDefaultProfileRejectsInvalidName(t *testing.T) {
	_, err := DumpDefaultProfile("stktest*")
	assert.ErrorContains(t, err, "invalid default profile name")
}

func TestLoadDefaultProfileValidatesNameBeforeCache(t *testing.T) {
	// The name is validated before the loaded-profile cache is read, so the
	// result is the same on a host with AppArmor and on one without.
	err := LoadDefaultProfile("stktest*")
	assert.ErrorContains(t, err, "invalid default profile name")
}

func TestDumpDefaultProfile(t *testing.T) {
	if _, err := aaParser(nil, "--version"); err != nil {
		t.Skipf("apparmor_parser not available: %+v", err)
	}
	name := "test-dump-default-profile"
	prof, err := DumpDefaultProfile(name)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("Generated profile %q", name)
	t.Log(prof)
}

func TestLoadDefaultProfileMissingRuntimeDir(t *testing.T) {
	testutil.RequiresRoot(t)
	if !pkgapparmor.HostSupports() {
		t.Skip("apparmor not available")
	}
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(t.TempDir(), "nonexistent"))
	name := "test-load-default-profile"
	if err := LoadDefaultProfile(name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.WriteFile("/sys/kernel/security/apparmor/.remove", []byte(name), 0); err != nil {
			t.Error(err)
		}
	})
	loaded, err := isLoaded(name)
	if err != nil {
		t.Fatal(err)
	}
	if !loaded {
		t.Fatalf("profile %q is not loaded", name)
	}
}
