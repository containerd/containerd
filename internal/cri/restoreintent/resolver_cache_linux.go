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
	"io"
	"os"
	"sync"

	"golang.org/x/sys/unix"
)

// verifyCache remembers which (trusted root, manifest digest) artifact already
// passed full content verification, so a restore that touches the same artifact
// from four CRI entry points (RunPodSandbox validation, session Prepare, pod
// sandbox controller Start, and the phase-two workload Start) hashes the
// multi-GB memory image once instead of four times. Re-hashing the memory image
// is the dominant cost of the restore pre-flight on large checkpoints.
//
// Reuse is gated on two cheap checks that detect republication:
//
//  1. The artifact directory signature (device, inode, ctime). The trusted
//     publisher writes a new artifact tree into a staging directory and
//     atomically renames it onto artifacts/<digest>, so any republication
//     changes the directory inode and ctime. An in-place rewrite inside the
//     same directory is outside the publication contract.
//  2. The config.dump content hash. It is at most 64 KiB, carries the source
//     identity, and is cheap enough to re-hash on every lookup. Its digest
//     changing drops the cache even when the directory is reused.
//
// The expensive memory/state hashes are only reused while the directory and
// metadata signature remain the ones that were verified. If either check
// fails, the entry is dropped and Resolve performs a full verification again.
type verifyCacheKey struct {
	root   string
	digest string
}

// dirSignature captures the identity and metadata-change time of an artifact
// directory. Renaming a freshly published tree onto the path moves ctime and
// usually the inode, so a republish is observable without hashing file bodies.
type dirSignature struct {
	dev       uint64
	ino       uint64
	ctimeNsec int64
}

type verifyCacheEntry struct {
	dir            string
	dirSignature   dirSignature
	configDumpHash [sha256.Size]byte
}

type verifyCacheStore struct {
	mu      sync.Mutex
	entries map[verifyCacheKey]verifyCacheEntry
	order   []verifyCacheKey
	hits    uint64
	misses  uint64
	stale   uint64
}

const verifyCacheMaxEntries = 32

var resolveVerifyCache = &verifyCacheStore{entries: make(map[verifyCacheKey]verifyCacheEntry)}

func signatureOfDirAt(dirFD int) (dirSignature, bool) {
	var st unix.Stat_t
	if err := unix.Fstat(dirFD, &st); err != nil {
		return dirSignature{}, false
	}
	return dirSignature{dev: st.Dev, ino: st.Ino, ctimeNsec: st.Ctim.Nano()}, true
}

// hashConfigDumpAt re-reads config.dump through the already-open directory and
// returns its SHA-256. Resolve only calls lookup after it has opened the
// artifact directory without following symlinks.
func hashConfigDumpAt(dirFD int) ([sha256.Size]byte, bool) {
	var out [sha256.Size]byte
	fd, err := unix.Openat(dirFD, "config.dump", unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return out, false
	}
	f := os.NewFile(uintptr(fd), "config.dump")
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxConfigDumpBytes {
		return out, false
	}
	h := sha256.New()
	if n, err := io.CopyN(h, f, info.Size()); err != nil || n != info.Size() {
		return out, false
	}
	copy(out[:], h.Sum(nil))
	return out, true
}

// lookup returns the cached artifact directory when the directory signature and
// config.dump hash still match what was verified. A failed check drops the
// entry so the caller re-verifies.
func (s *verifyCacheStore) lookup(key verifyCacheKey, artifactDirFD int) (string, bool) {
	s.mu.Lock()
	entry, ok := s.entries[key]
	s.mu.Unlock()
	if !ok {
		s.mu.Lock()
		s.misses++
		s.mu.Unlock()
		return "", false
	}
	sig, ok := signatureOfDirAt(artifactDirFD)
	if !ok || sig != entry.dirSignature {
		s.drop(key, true)
		return "", false
	}
	configHash, ok := hashConfigDumpAt(artifactDirFD)
	if !ok || configHash != entry.configDumpHash {
		s.drop(key, true)
		return "", false
	}
	s.mu.Lock()
	s.hits++
	s.mu.Unlock()
	return entry.dir, true
}

func (s *verifyCacheStore) drop(key verifyCacheKey, stale bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.entries[key]; !exists {
		return
	}
	delete(s.entries, key)
	for i, k := range s.order {
		if k == key {
			s.order = append(s.order[:i], s.order[i+1:]...)
			break
		}
	}
	if stale {
		s.stale++
	}
}

// store records a successful full verification. It is a no-op when the
// directory cannot be re-stat'ed or config.dump re-read, so a cache hiccup
// never fails a verify.
func (s *verifyCacheStore) store(key verifyCacheKey, dir string, artifactDirFD int) {
	sig, ok := signatureOfDirAt(artifactDirFD)
	if !ok {
		return
	}
	configHash, ok := hashConfigDumpAt(artifactDirFD)
	if !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.entries[key]; !exists {
		if len(s.order) >= verifyCacheMaxEntries {
			oldest := s.order[0]
			s.order = s.order[1:]
			delete(s.entries, oldest)
		}
		s.order = append(s.order, key)
	}
	s.entries[key] = verifyCacheEntry{dir: dir, dirSignature: sig, configDumpHash: configHash}
}

// VerifyCacheStats reports how often verification was skipped. It exists so the
// restore path can log the deduplication effect and tests can assert on it.
type VerifyCacheStats struct {
	Hits   uint64
	Misses uint64
	Stale  uint64
	Size   int
}

func VerifyCacheStatsSnapshot() VerifyCacheStats {
	resolveVerifyCache.mu.Lock()
	defer resolveVerifyCache.mu.Unlock()
	return VerifyCacheStats{
		Hits:   resolveVerifyCache.hits,
		Misses: resolveVerifyCache.misses,
		Stale:  resolveVerifyCache.stale,
		Size:   len(resolveVerifyCache.entries),
	}
}

// ResetVerifyCache drops every cached verification and its counters. Tests use
// it; production paths never need to since entries are self-invalidating.
func ResetVerifyCache() {
	resolveVerifyCache.mu.Lock()
	defer resolveVerifyCache.mu.Unlock()
	resolveVerifyCache.entries = make(map[verifyCacheKey]verifyCacheEntry)
	resolveVerifyCache.order = nil
	resolveVerifyCache.hits = 0
	resolveVerifyCache.misses = 0
	resolveVerifyCache.stale = 0
}
