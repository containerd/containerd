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
	"os"
	"path/filepath"
	"testing"
)

// cacheTestRoot lays out a valid artifact tree from the shared w11 fixture and
// returns the trusted root and the manifest digest.
func cacheTestRoot(t *testing.T) (string, string) {
	t.Helper()
	ResetVerifyCache()
	t.Cleanup(ResetVerifyCache)
	root := t.TempDir()
	raw := w11Manifest()
	return root, w11Put(t, root, raw)
}

func TestResolveCacheDeduplicatesVerification(t *testing.T) {
	root, digest := cacheTestRoot(t)
	ResetVerifyCache()

	for i := 0; i < 4; i++ {
		if _, err := Resolve(root, digest); err != nil {
			t.Fatalf("resolve #%d: %v", i+1, err)
		}
	}
	stats := VerifyCacheStatsSnapshot()
	if stats.Hits != 3 {
		t.Fatalf("expected 3 cache hits for 4 resolves, got %+v", stats)
	}
	if stats.Misses != 1 {
		t.Fatalf("expected exactly one miss (the first resolve), got %+v", stats)
	}
	if stats.Size != 1 {
		t.Fatalf("expected a single cached artifact identity, got %+v", stats)
	}
}

func TestResolveCacheInvalidatesOnRepublish(t *testing.T) {
	root, digest := cacheTestRoot(t)
	ResetVerifyCache()
	if _, err := Resolve(root, digest); err != nil {
		t.Fatalf("first resolve: %v", err)
	}
	if stats := VerifyCacheStatsSnapshot(); stats.Size != 1 {
		t.Fatalf("expected artifact cached after first resolve, got %+v", stats)
	}

	// Republish the artifact the way the trusted publisher does: write a fresh
	// tree into a staging directory and rename it onto artifacts/<digest>. The
	// directory inode/ctime changes, so the cached verification must be dropped
	// and the new body re-hashed, which now fails because memory no longer
	// matches the manifest digest.
	hex := digest[len("sha256:"):]
	artifactDir := filepath.Join(root, "artifacts", hex)
	staged := artifactDir + ".staged"
	if err := os.MkdirAll(staged, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staged, "config.dump"), []byte(`{"id":"source-workload","name":"source-workload","checkpointedTime":"2026-01-02T03:04:05Z","source":`+resolverSourceJSON+`}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staged, "memory"), []byte("different-memory"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staged, "state"), w11State, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(artifactDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(staged, artifactDir); err != nil {
		t.Fatal(err)
	}

	if _, err := Resolve(root, digest); err == nil {
		t.Fatal("expected digest mismatch after artifact republish, got nil")
	}
	stats := VerifyCacheStatsSnapshot()
	if stats.Stale == 0 {
		t.Fatalf("expected the republished artifact to invalidate the cache, got %+v", stats)
	}
}

func TestResolveCacheSeparatesDigests(t *testing.T) {
	root, first := cacheTestRoot(t)
	ResetVerifyCache()

	secondRaw := w11Manifest()
	// Change only the evidence field so the manifest digest differs while the
	// referenced memory/state artifacts stay identical.
	secondRaw = []byte(replaceOnce(string(secondRaw), `"evidence":"sha256:evidence"`, `"evidence":"sha256:other"`))
	second := w11Put(t, root, secondRaw)
	if first == second {
		t.Fatal("fixture digests unexpectedly equal")
	}

	if _, err := Resolve(root, first); err != nil {
		t.Fatalf("resolve first: %v", err)
	}
	if _, err := Resolve(root, second); err != nil {
		t.Fatalf("resolve second: %v", err)
	}
	stats := VerifyCacheStatsSnapshot()
	if stats.Size != 2 {
		t.Fatalf("expected both artifact identities cached, got %+v", stats)
	}
	if stats.Hits != 0 {
		t.Fatalf("expected no cross-digest hits, got %+v", stats)
	}
}

func replaceOnce(s, old, new string) string {
	for i := 0; i+len(old) <= len(s); i++ {
		if s[i:i+len(old)] == old {
			return s[:i] + new + s[i+len(old):]
		}
	}
	return s
}

func TestTargetCPUProfileDefaultAndOverride(t *testing.T) {
	original := TargetCPUProfile()
	t.Cleanup(func() { SetTargetCPUProfile(original) })

	SetTargetCPUProfile("")
	if got := TargetCPUProfile(); got != DefaultCPUProfile {
		t.Fatalf("empty profile = %q, want default %q", got, DefaultCPUProfile)
	}
	SetTargetCPUProfile("deferred-v1")
	if got := TargetCPUProfile(); got != "deferred-v1" {
		t.Fatalf("override profile = %q, want deferred-v1", got)
	}
}

func TestResolveAdmitsDeferredCPUProfileWhenConfigured(t *testing.T) {
	root := t.TempDir()
	ResetVerifyCache()
	t.Cleanup(ResetVerifyCache)
	t.Cleanup(func() { SetTargetCPUProfile(DefaultCPUProfile) })

	// Real 221 manifests record cpu_template "deferred-v1"; the default T2
	// comparison would reject them. With the node profile configured to match,
	// admission must pass.
	raw := []byte(replaceOnce(string(w11Manifest()), `"cpu_template":"T2"`, `"cpu_template":"deferred-v1"`))
	digest := w11Put(t, root, raw)

	if _, err := Resolve(root, digest); err == nil {
		t.Fatal("expected admission to reject deferred-v1 while the node profile is T2")
	}

	SetTargetCPUProfile("deferred-v1")
	if _, err := Resolve(root, digest); err != nil {
		t.Fatalf("expected admission to accept deferred-v1 once configured, got %v", err)
	}
}
