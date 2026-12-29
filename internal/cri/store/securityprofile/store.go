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

// Package securityprofile stores validated OCI seccomp artifacts independently of images.
package securityprofile

import (
	"bytes"
	"cmp"

	// Register the hash implementations used by go-digest for profile references.
	_ "crypto/sha256"
	_ "crypto/sha512"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/containerd/containerd/v2/pkg/atomicfile"
	"github.com/containerd/errdefs"
	"github.com/containerd/log"
	"github.com/distribution/reference"
	digest "github.com/opencontainers/go-digest"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
	merger "sigs.k8s.io/security-profiles-merger/seccomp"
)

// MaxSize bounds an untrusted seccomp document before decoding it.
const (
	MaxSize              = 1 << 20
	MaxRefsPerProfile    = 256
	MaxRecordSize        = 2 << 20
	currentRecordVersion = 1
	staleTempFileAge     = 24 * time.Hour
	tempFilePrefix       = ".security-profile-tmp-"
)

// ErrInvalidArtifact distinguishes rejected input from storage failures.
var ErrInvalidArtifact = errors.New("invalid security profile artifact")

var errCorruptRecord = errors.New("corrupt security profile record")

func corruptRecord(err error) error {
	return fmt.Errorf("%w: %v", errCorruptRecord, err)
}

// Store has no eviction policy: the kubelet owns profile lifetime.
// Registry operations must happen outside its lock.
type Store struct {
	mu    sync.RWMutex
	root  string
	index map[digest.Digest]metadata
	size  uint64
	usage atomic.Pointer[storeUsage]
}

type metadata struct {
	refs []string
	size uint64
	file os.FileInfo
}

type storeUsage struct {
	count uint64
	size  uint64
}

type record struct {
	Version      int                          `json:"version,omitempty"`
	Digest       digest.Digest                `json:"digest"`
	ManifestSize int64                        `json:"manifestSize,omitempty"`
	Refs         []string                     `json:"refs"`
	Approvals    map[string]map[string]string `json:"approvals,omitempty"`
	Data         json.RawMessage              `json:"data"`
	profile      *specs.LinuxSeccomp
}

// NewStore opens the profile directory without registering it for image garbage collection.
func NewStore(root string) (*Store, error) {
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	if err := removeStaleTempFiles(root); err != nil {
		return nil, err
	}
	s := &Store{root: root, index: make(map[digest.Digest]metadata)}
	if err := s.recoverIndex(); err != nil {
		return nil, err
	}
	s.publishUsage()
	return s, nil
}

func removeStaleTempFiles(root string) error {
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	cutoff := time.Now().Add(-staleTempFileAge)
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, tempFilePrefix) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || !info.ModTime().Before(cutoff) {
			continue
		}
		if err := os.Remove(filepath.Join(root, entry.Name())); err != nil && !os.IsNotExist(err) {
			return err
		}
		log.L.WithField("path", filepath.Join(root, entry.Name())).Warn("removed stale security profile temporary file")
	}
	return nil
}

// ReferenceDigest requires a named, digest-pinned reference. Tags alone are mutable.
func ReferenceDigest(ref string) (digest.Digest, error) {
	named, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return "", err
	}
	canonical, ok := named.(reference.Canonical)
	if !ok {
		return "", errors.New("security profile reference must be digest-pinned")
	}
	d := canonical.Digest()
	if err := d.Validate(); err != nil {
		return "", err
	}
	return d, nil
}

// Decode validates the untrusted document on both pull and use, including cached pulls.
func Decode(data []byte) (*specs.LinuxSeccomp, error) {
	if len(data) > MaxSize {
		return nil, fmt.Errorf("security profile exceeds %d bytes", MaxSize)
	}
	var profile specs.LinuxSeccomp
	if err := merger.UnmarshalStrict(data, &profile); err != nil {
		return nil, err
	}
	if err := merger.ValidateArtifact(&profile); err != nil {
		return nil, err
	}
	return &profile, nil
}

func (s *Store) path(d digest.Digest) string {
	return filepath.Join(s.root, d.Algorithm().String()+"-"+d.Encoded()+".json")
}

func (s *Store) readRecordFile(path string) (*record, error) {
	// Opening a FIFO for reading can block before the post-open Stat.
	info, err := os.Lstat(path)
	var f *os.File
	if err == nil {
		if !info.Mode().IsRegular() {
			return nil, corruptRecord(errors.New("record is not a regular file"))
		}
		f, err = os.Open(path)
	}
	if os.IsNotExist(err) {
		// Windows also reports a missing path when a parent is a regular file.
		root, statErr := os.Stat(s.root)
		if statErr != nil {
			return nil, statErr
		}
		if !root.IsDir() {
			return nil, &os.PathError{Op: "open", Path: s.root, Err: syscall.ENOTDIR}
		}
		return nil, fmt.Errorf("security profile: %w", errdefs.ErrNotFound)
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err = f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, corruptRecord(errors.New("record is not a regular file"))
	}
	if info.Size() > MaxRecordSize {
		return nil, corruptRecord(fmt.Errorf("record exceeds %d bytes", MaxRecordSize))
	}
	data, err := io.ReadAll(io.LimitReader(f, MaxRecordSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > MaxRecordSize {
		return nil, corruptRecord(fmt.Errorf("record exceeds %d bytes", MaxRecordSize))
	}
	var r record
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, corruptRecord(err)
	}
	if err := r.Digest.Validate(); err != nil {
		return nil, corruptRecord(err)
	}
	if r.Version != currentRecordVersion {
		return nil, corruptRecord(fmt.Errorf("unsupported record version %d", r.Version))
	}
	if len(r.Refs) == 0 {
		return nil, corruptRecord(errors.New("record has no references"))
	}
	if len(r.Refs) > MaxRefsPerProfile {
		return nil, corruptRecord(fmt.Errorf("reference limit (%d) exceeded", MaxRefsPerProfile))
	}
	seen := make(map[string]struct{}, len(r.Refs))
	for _, ref := range r.Refs {
		d, err := ReferenceDigest(ref)
		if err != nil || d != r.Digest {
			return nil, corruptRecord(errors.New("reference digest mismatch"))
		}
		if _, ok := seen[ref]; ok {
			return nil, corruptRecord(errors.New("duplicate reference"))
		}
		seen[ref] = struct{}{}
	}
	if r.ManifestSize < 0 || r.ManifestSize > MaxSize {
		return nil, corruptRecord(errors.New("invalid manifest size"))
	}
	r.profile, err = Decode(r.Data)
	if err != nil {
		return nil, corruptRecord(err)
	}
	return &r, nil
}

func (s *Store) readRecord(d digest.Digest) (*record, error) {
	r, err := s.readRecordFile(s.path(d))
	if err != nil {
		if errdefs.IsNotFound(err) {
			return nil, fmt.Errorf("security profile %s: %w", d, errdefs.ErrNotFound)
		}
		return nil, err
	}
	if r.Digest != d {
		return nil, corruptRecord(errors.New("digest mismatch"))
	}
	return r, nil
}

// Usage returns a consistent in-memory snapshot without acquiring the store's
// operation lock, accessing disk, or decoding profiles.
func (s *Store) Usage() (count, size uint64) {
	if usage := s.usage.Load(); usage != nil {
		return usage.count, usage.size
	}
	return 0, 0
}

// publishUsage is called during initialization or with mu held.
func (s *Store) publishUsage() {
	s.usage.Store(&storeUsage{count: uint64(len(s.index)), size: s.size})
}

func (s *Store) indexRecord(r *record, file os.FileInfo) {
	s.size -= s.index[r.Digest].size
	m := metadata{refs: r.Refs, size: uint64(len(r.Data)), file: file}
	s.index[r.Digest] = m
	s.size += m.size
}

func (s *Store) forget(d digest.Digest) {
	s.size -= s.index[d].size
	delete(s.index, d)
	s.publishUsage()
}

func (s *Store) write(r *record) error {
	// Compact without HTML escaping so storage cannot expand an accepted profile
	// past MaxSize when it is loaded after restart.
	var profileData bytes.Buffer
	if err := json.Compact(&profileData, r.Data); err != nil {
		return err
	}
	if profileData.Len() > MaxSize {
		return fmt.Errorf("security profile exceeds %d bytes", MaxSize)
	}
	r.Data = profileData.Bytes()
	r.Version = currentRecordVersion
	var recordData bytes.Buffer
	encoder := json.NewEncoder(&recordData)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(r); err != nil {
		return err
	}
	data := bytes.TrimSuffix(recordData.Bytes(), []byte("\n"))
	if len(data) > MaxRecordSize {
		return fmt.Errorf("security profile record exceeds %d bytes", MaxRecordSize)
	}
	f, err := atomicfile.NewWithTempPattern(s.path(r.Digest), 0600, tempFilePrefix)
	if err != nil {
		return err
	}
	defer f.Cancel()
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	info, err := os.Stat(s.path(r.Digest))
	if err != nil {
		return err
	}
	s.indexRecord(r, info)
	s.publishUsage()
	return nil
}

// Get looks up the pod's original reference, regardless of which mirror served it.
func (s *Store) Get(ref string) (*specs.LinuxSeccomp, error) {
	d, err := ReferenceDigest(ref)
	if err != nil {
		return nil, err
	}
	s.mu.RLock()
	r, err := s.readRecord(d)
	s.mu.RUnlock()
	if err != nil {
		return nil, err
	}
	if !slices.Contains(r.Refs, ref) {
		return nil, fmt.Errorf("security profile reference %q: %w", ref, errdefs.ErrNotFound)
	}
	return r.profile, nil
}

// Remember checks the current policy outside the store lock before publishing an alias.
func (s *Store) Remember(ref string, verify func(int64, map[string]string) (map[string]string, error)) (bool, error) {
	d, err := ReferenceDigest(ref)
	if err != nil {
		return false, err
	}
	s.mu.RLock()
	r, err := s.readRecord(d)
	s.mu.RUnlock()
	if errdefs.IsNotFound(err) {
		return false, nil
	}
	if errors.Is(err, errCorruptRecord) {
		s.mu.Lock()
		r, err = s.readRecord(d)
		if errors.Is(err, errCorruptRecord) {
			quarantineErr := s.quarantine(s.path(d))
			if quarantineErr == nil || os.IsNotExist(quarantineErr) {
				s.forget(d)
			}
			s.mu.Unlock()
			if quarantineErr != nil && !os.IsNotExist(quarantineErr) {
				return false, quarantineErr
			}
			log.L.WithError(err).WithField("digest", d.String()).Warn("quarantined corrupt security profile; allowing pull to retry")
			return false, nil
		}
		s.mu.Unlock()
		if errdefs.IsNotFound(err) {
			return false, nil
		}
	}
	if err != nil {
		return false, err
	}
	var approvals map[string]string
	if verify != nil {
		// Older records lack the descriptor size needed by image verifiers.
		if r.ManifestSize == 0 {
			return false, nil
		}
		approvals, err = verify(r.ManifestSize, maps.Clone(r.Approvals[ref]))
		if err != nil {
			return false, err
		}
	}
	if slices.Contains(r.Refs, ref) && maps.Equal(r.Approvals[ref], approvals) {
		return true, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Removal or another alias update may have raced with verification.
	r, err = s.readRecord(d)
	if errdefs.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := s.addReference(r, ref, approvals); err != nil {
		return false, err
	}
	return true, nil
}

// Put publishes a fully downloaded and validated artifact atomically.
func (s *Store) Put(ref string, data []byte, manifestSize int64, approvals map[string]string) error {
	if manifestSize <= 0 || manifestSize > MaxSize {
		return fmt.Errorf("%w: invalid manifest size", ErrInvalidArtifact)
	}
	d, err := ReferenceDigest(ref)
	if err != nil {
		return err
	}
	if _, err := Decode(data); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidArtifact, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.readRecord(d)
	if err != nil && !errdefs.IsNotFound(err) {
		return err
	}
	if r == nil {
		r = &record{Version: currentRecordVersion, Digest: d, Data: slices.Clone(data)}
	}
	r.ManifestSize = manifestSize
	return s.addReference(r, ref, approvals)
}

func (s *Store) addReference(r *record, ref string, approvals map[string]string) error {
	if !slices.Contains(r.Refs, ref) {
		if len(r.Refs) >= MaxRefsPerProfile {
			return fmt.Errorf("security profile reference limit (%d) exceeded: %w", MaxRefsPerProfile, errdefs.ErrResourceExhausted)
		}
		r.Refs = append(r.Refs, ref)
		slices.Sort(r.Refs)
	}
	if len(approvals) == 0 {
		delete(r.Approvals, ref)
	} else {
		if r.Approvals == nil {
			r.Approvals = make(map[string]map[string]string)
		}
		r.Approvals[ref] = approvals
	}
	return s.write(r)
}

// List reports stored profiles in digest order.
func (s *Store) List() ([]*runtime.SecurityProfileInfo, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	profiles := make([]*runtime.SecurityProfileInfo, 0, len(s.index))
	for d, m := range s.index {
		info, err := os.Stat(s.path(d))
		if err != nil {
			return nil, err
		}
		// Only reread records changed outside the store since validation.
		if !os.SameFile(info, m.file) || info.Size() != m.file.Size() || !info.ModTime().Equal(m.file.ModTime()) {
			r, err := s.readRecord(d)
			if errors.Is(err, errCorruptRecord) {
				log.L.WithError(err).WithField("digest", d).Warn("skipping invalid security profile record")
				continue
			}
			if err != nil {
				return nil, err
			}
			m.refs, m.size = r.Refs, uint64(len(r.Data))
		}
		profiles = append(profiles, &runtime.SecurityProfileInfo{Digest: d.String(), Refs: slices.Clone(m.refs), Size: m.size})
	}
	slices.SortFunc(profiles, func(a, b *runtime.SecurityProfileInfo) int { return cmp.Compare(a.Digest, b.Digest) })
	return profiles, nil
}

func (s *Store) recoverIndex() error {
	entries, err := os.ReadDir(s.root)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		path := filepath.Join(s.root, entry.Name())
		r, recordErr := s.readRecordFile(path)
		if recordErr == nil && filepath.Base(s.path(r.Digest)) != entry.Name() {
			recordErr = corruptRecord(errors.New("filename does not match digest"))
		}
		if recordErr != nil {
			if !errors.Is(recordErr, errCorruptRecord) {
				return recordErr
			}
			quarantineErr := s.quarantine(path)
			if quarantineErr != nil && !os.IsNotExist(quarantineErr) {
				return fmt.Errorf("quarantine invalid security profile record %q: %w", path, quarantineErr)
			}
			log.L.WithError(recordErr).WithField("path", path).Warn("quarantined invalid security profile record")
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		s.indexRecord(r, info)
	}
	return nil
}

func (s *Store) quarantine(path string) error {
	quarantinePath := fmt.Sprintf("%s.corrupt-%d", path, time.Now().UnixNano())
	return os.Rename(path, quarantinePath)
}

// Remove deletes a profile by manifest digest; an absent profile succeeds.
func (s *Store) Remove(value string) error {
	d, err := digest.Parse(value)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	err = os.Remove(s.path(d))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	s.forget(d)
	return nil
}
