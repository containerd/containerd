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

package restoreintent

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	testManifestDirMode  = 0o700
	testManifestFileMode = 0o600
)

var (
	w11Memory = []byte("memory-data")
	w11State  = []byte("state-data")
)

// Version 1 wire fixture mirrors Kata's w7ManifestFixture. This is declaration
// compatibility, not actual BOM, device, lease or paused-window verification.
func w11Manifest() []byte {
	d := "sha256:" + strings.Repeat("a", 64)
	memoryDigest := fmt.Sprintf("sha256:%x", sha256.Sum256(w11Memory))
	stateDigest := fmt.Sprintf("sha256:%x", sha256.Sum256(w11State))
	return []byte(fmt.Sprintf(`{"schema_version":1,"logical_template":"firecracker-x86-v1","profile_id":"intel-t2-v1","architecture":"amd64","cpu_template":"T2","status":"verified","evidence":"sha256:evidence","bom":{"firecracker":%q,"jailer":%q,"kernel":%q,"rootfs":%q,"shim":%q,"agent":%q},"resources":{"vcpus":2,"memory_mib":2080},"memory":{"name":"memory","digest":%q,"size":%d},"state":{"name":"state","digest":%q,"size":%d},"source":{"sandbox_id":"source-sandbox","infra":{"guest_id":"source-infra","init_exec_token":"infra-init"},"workload":{"guest_id":"source-workload","init_exec_token":"workload-init"}},"disks":[{"role":"infra","slot":"drive-0","snapshot_key":"source-infra-snap","lease_id":"source-infra-lease","owner_id":"source-infra","device":{"major":253,"minor":10,"dm_uuid":"dm-source-infra"}},{"role":"workload","slot":"drive-1","snapshot_key":"source-workload-snap","lease_id":"source-workload-lease","owner_id":"source-workload","device":{"major":253,"minor":11,"dm_uuid":"dm-source-workload"}}]}`, d, d, d, d, d, d, memoryDigest, len(w11Memory), stateDigest, len(w11State)))
}

func w11Put(t *testing.T, root string, raw []byte) string {
	t.Helper()
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256(raw))
	hex := strings.TrimPrefix(digest, "sha256:")
	manifestDir := filepath.Join(root, "restore-manifests")
	artifactDir := filepath.Join(root, "artifacts", hex)
	if err := os.MkdirAll(manifestDir, testManifestDirMode); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(artifactDir, testManifestDirMode); err != nil {
		t.Fatal(err)
	}
	for name, artifact := range map[string][]byte{
		"config.dump": []byte(`{"id":"source-workload","name":"source-workload","checkpointedTime":"2026-01-02T03:04:05Z","source":` + resolverSourceJSON + `}`),
		"memory":      w11Memory,
		"state":       w11State,
	} {
		if err := os.WriteFile(filepath.Join(artifactDir, name), artifact, testManifestFileMode); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(manifestDir, hex), raw, testManifestFileMode); err != nil {
		t.Fatal(err)
	}
	return digest
}

func TestW11ResolverRealFile(t *testing.T) {
	root := t.TempDir()
	raw := w11Manifest()
	digest := w11Put(t, root, raw)
	got, err := Resolve(root, digest)
	if err != nil {
		t.Fatalf("valid digest file rejected: %v", err)
	}
	want := filepath.Join(root, "artifacts", strings.TrimPrefix(digest, "sha256:"))
	if got != want {
		t.Fatalf("resolved path = %q, want %q", got, want)
	}
	for name, content := range map[string][]byte{"memory": w11Memory, "state": w11State} {
		gotContent, err := os.ReadFile(filepath.Join(got, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if string(gotContent) != string(content) {
			t.Fatalf("%s content = %q, want %q", name, gotContent, content)
		}
	}
}

func TestW11ResolverConfigDump(t *testing.T) {
	tests := []struct {
		name    string
		content string
		mutate  func(t *testing.T, path string)
	}{
		{name: "valid", content: `{"id":"source-workload","name":"source-workload","checkpointedTime":"0001-01-01T00:00:00Z","source":` + resolverSourceJSON + `}`},
		{name: "missing", mutate: func(t *testing.T, path string) {
			t.Helper()
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "symlink", mutate: func(t *testing.T, path string) {
			t.Helper()
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("/etc/passwd", path); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "directory", mutate: func(t *testing.T, path string) {
			t.Helper()
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(path, testManifestDirMode); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "malformed", content: `{"id":`},
		{name: "empty", content: " "},
		{name: "oversize", content: strings.Repeat("x", maxConfigDumpBytes+1)},
		{name: "non-object", content: `[]`},
		{name: "missing-field", content: `{"id":"source-workload","name":"source-workload"}`},
		{name: "invalid-time", content: `{"id":"source-workload","name":"source-workload","checkpointedTime":"not-a-time"}`},
		{name: "duplicate", content: `{"id":"source-workload","id":"source-workload","name":"source-workload","checkpointedTime":"2026-01-02T03:04:05Z"}`},
		{name: "unknown", content: `{"id":"source-workload","name":"source-workload","checkpointedTime":"2026-01-02T03:04:05Z","extra":true}`},
		{name: "trailing", content: `{"id":"source-workload","name":"source-workload","checkpointedTime":"2026-01-02T03:04:05Z"} {}`},
		{name: "mismatched-id", content: `{"id":"other","name":"source-workload","checkpointedTime":"2026-01-02T03:04:05Z"}`},
		{name: "mismatched-name", content: `{"id":"source-workload","name":"other","checkpointedTime":"2026-01-02T03:04:05Z"}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			digest := w11Put(t, root, w11Manifest())
			path := filepath.Join(root, "artifacts", strings.TrimPrefix(digest, "sha256:"), "config.dump")
			if tc.content != "" {
				if err := os.WriteFile(path, []byte(tc.content), testManifestFileMode); err != nil {
					t.Fatal(err)
				}
			}
			if tc.mutate != nil {
				tc.mutate(t, path)
			}
			_, err := Resolve(root, digest)
			if tc.name == "valid" && err != nil {
				t.Fatalf("valid config.dump rejected: %v", err)
			}
			if tc.name != "valid" && err == nil {
				t.Fatal("invalid config.dump accepted")
			}
		})
	}
}

func TestW11ResolverRejectsUnsafeInputs(t *testing.T) {
	for _, name := range []string{"hash", "oversize", "json", "alias", "duplicate", "missing", "symlink", "directory", "root-symlink", "path", "artifact-hash", "artifact-size", "artifact-symlink", "artifact-name", "artifacts-symlink", "digest-directory-symlink"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			raw := w11Manifest()
			switch name {
			case "oversize":
				raw = []byte(strings.Repeat("x", maxManifestBytes+1))
			case "json":
				raw = []byte(`{"schema_version":`)
			case "alias":
				raw = []byte(strings.Replace(string(raw), "schema_version", "Schema_Version", 1))
			case "duplicate":
				raw = []byte(strings.Replace(string(raw), `"schema_version":1`, `"schema_version":1,"schema_version":1`, 1))
			case "missing":
				raw = []byte(strings.Replace(string(raw), `"vcpus":2,`, "", 1))
			case "artifact-size":
				raw = []byte(strings.Replace(string(raw), fmt.Sprintf(`"size":%d`, len(w11Memory)), `"size":999`, 1))
			case "artifact-name":
				raw = []byte(strings.Replace(string(raw), `"name":"memory"`, `"name":"../memory"`, 1))
			}
			digest := w11Put(t, root, raw)
			path := filepath.Join(root, "restore-manifests", strings.TrimPrefix(digest, "sha256:"))
			switch name {
			case "hash":
				os.WriteFile(path, []byte("changed"), testManifestFileMode)
			case "symlink":
				os.Remove(path)
				if err := os.Symlink("/etc/passwd", path); err != nil {
					t.Fatal(err)
				}
			case "directory":
				os.Remove(path)
				os.Mkdir(path, testManifestDirMode)
			case "root-symlink":
				link := filepath.Join(t.TempDir(), "link")
				if err := os.Symlink(root, link); err != nil {
					t.Fatal(err)
				}
				root = link
			case "path":
				digest = "../secret"
			case "artifact-hash":
				os.WriteFile(filepath.Join(root, "artifacts", strings.TrimPrefix(digest, "sha256:"), "memory"), []byte("changed-data"), testManifestFileMode)
			case "artifact-symlink":
				artifactPath := filepath.Join(root, "artifacts", strings.TrimPrefix(digest, "sha256:"), "memory")
				os.Remove(artifactPath)
				if err := os.Symlink("/etc/passwd", artifactPath); err != nil {
					t.Fatal(err)
				}
			case "artifacts-symlink":
				artifactsPath := filepath.Join(root, "artifacts")
				target := filepath.Join(t.TempDir(), "artifacts")
				if err := os.Rename(artifactsPath, target); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, artifactsPath); err != nil {
					t.Fatal(err)
				}
			case "digest-directory-symlink":
				artifactPath := filepath.Join(root, "artifacts", strings.TrimPrefix(digest, "sha256:"))
				target := filepath.Join(t.TempDir(), "artifact")
				if err := os.Rename(artifactPath, target); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, artifactPath); err != nil {
					t.Fatal(err)
				}
			}
			_, err := Resolve(root, digest)
			if err == nil {
				t.Fatal("unsafe source accepted")
			}
			if strings.Contains(err.Error(), root) || strings.Contains(err.Error(), string(raw)) {
				t.Fatal("resolver leaked input")
			}
		})
	}
}
