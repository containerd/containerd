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
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const resolverSourceJSON = `{"sandbox_id":"source-sandbox","infra":{"guest_id":"source-infra","init_exec_token":"infra-init"},"workload":{"guest_id":"source-workload","init_exec_token":"workload-init"}}`

func TestResolverSourceMatchesManifest(t *testing.T) {
	metadata := `{"id":"source-workload","name":"source-workload","checkpointedTime":"2026-01-02T03:04:05Z","source":` + resolverSourceJSON + `}`
	for _, test := range []struct {
		name  string
		raw   string
		valid bool
	}{
		{name: "complete", raw: metadata, valid: true},
		{name: "legacy-missing-source", raw: `{"id":"source-workload","name":"source-workload","checkpointedTime":"2026-01-02T03:04:05Z"}`},
		{name: "sandbox-conflict", raw: strings.Replace(metadata, "source-sandbox", "other-sandbox", 1)},
		{name: "infra-conflict", raw: strings.Replace(metadata, "source-infra", "other-infra", 1)},
		{name: "infra-init-conflict", raw: strings.Replace(metadata, "infra-init", "other-init", 1)},
		{name: "workload-init-conflict", raw: strings.Replace(metadata, "workload-init", "other-init", 1)},
		{name: "missing-init", raw: strings.Replace(metadata, `,"init_exec_token":"infra-init"`, "", 1)},
		{name: "duplicate-source-field", raw: strings.Replace(metadata, `"sandbox_id":"source-sandbox"`, `"sandbox_id":"source-sandbox","sandbox_id":"source-sandbox"`, 1)},
		{name: "unknown-source-field", raw: strings.Replace(metadata, `"sandbox_id":"source-sandbox"`, `"sandbox_id":"source-sandbox","extra":true`, 1)},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			digest := w11Put(t, root, w11Manifest())
			path := filepath.Join(root, "artifacts", strings.TrimPrefix(digest, "sha256:"), "config.dump")
			if err := os.WriteFile(path, []byte(test.raw), testManifestFileMode); err != nil {
				t.Fatal(err)
			}
			_, err := Resolve(root, digest)
			if test.valid && err != nil {
				t.Fatal(fmt.Errorf("valid source contract rejected: %w", err))
			}
			if !test.valid && err == nil {
				t.Fatal("incomplete or conflicting source contract accepted")
			}
		})
	}
}
