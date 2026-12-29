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
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"golang.org/x/sys/unix"
)

const (
	maxManifestBytes   = 64 * 1024
	maxConfigDumpBytes = 64 * 1024
)

type artifactDeclaration struct {
	Name   string `json:"name"`
	Digest string `json:"digest"`
	Size   int64  `json:"size"`
}

type runtimeBOM struct {
	Firecracker string `json:"firecracker"`
	Jailer      string `json:"jailer"`
	Kernel      string `json:"kernel"`
	Rootfs      string `json:"rootfs"`
	Shim        string `json:"shim"`
	Agent       string `json:"agent"`
}

type artifactManifest struct {
	LogicalTemplate string              `json:"logical_template"`
	ProfileID       string              `json:"profile_id"`
	Architecture    string              `json:"architecture"`
	CPUTemplate     string              `json:"cpu_template"`
	Status          string              `json:"status"`
	Evidence        string              `json:"evidence"`
	BOM             runtimeBOM          `json:"bom"`
	Memory          artifactDeclaration `json:"memory"`
	State           artifactDeclaration `json:"state"`
	Source          restoreSource       `json:"source"`
}

type restoreGuest struct {
	GuestID       string `json:"guest_id"`
	InitExecToken string `json:"init_exec_token"`
}

type restoreSource struct {
	SandboxID string       `json:"sandbox_id"`
	Infra     restoreGuest `json:"infra"`
	Workload  restoreGuest `json:"workload"`
}

type restoreConfigDump struct {
	ID               string        `json:"id"`
	Name             string        `json:"name"`
	CheckpointedTime time.Time     `json:"checkpointedTime"`
	Source           restoreSource `json:"source"`
}

var configDumpShape = map[string]any{
	"id":               "string",
	"name":             "string",
	"checkpointedTime": "string",
	"source":           manifestV1["source"],
	// Writable-rootfs checkpoints declare the exported block drives
	// (rootfs diffs). The kata shim consumes them; the resolver only
	// tolerates their presence.
	"block_drives": "opt:any",
}

// Resolve validates a digest-addressed manifest, its restore metadata, and its
// memory and state artifacts beneath a trusted root. It returns only the trusted, derived
// artifact directory and never a path supplied by the manifest or workload.
func Resolve(root, digest string) (string, error) {
	if !digestPattern.MatchString(digest) {
		return "", fmt.Errorf("invalid artifact reference: %w", errdefs.ErrInvalidArgument)
	}
	rootFD, err := openRoot(root)
	if err != nil {
		return "", fmt.Errorf("artifact store unavailable: %w", errdefs.ErrFailedPrecondition)
	}
	defer unix.Close(rootFD)

	manifestsFD, err := openDirectoryAt(rootFD, "restore-manifests")
	if err != nil {
		return "", fmt.Errorf("manifest store unavailable: %w", errdefs.ErrFailedPrecondition)
	}
	defer unix.Close(manifestsFD)

	hex := strings.TrimPrefix(digest, "sha256:")
	raw, err := readManifestAt(manifestsFD, hex, digest)
	if err != nil {
		return "", fmt.Errorf("invalid restore manifest: %w", err)
	}
	if err := validateWire(raw); err != nil {
		return "", fmt.Errorf("invalid artifact declaration: %w", errdefs.ErrInvalidArgument)
	}
	var manifest artifactManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return "", fmt.Errorf("invalid artifact declaration: %w", errdefs.ErrInvalidArgument)
	}
	if err := ValidateProfileAdmission(ProfileAdmission{
		LogicalTemplate: manifest.LogicalTemplate,
		ProfileID:       manifest.ProfileID,
		Architecture:    manifest.Architecture,
		CPUTemplate:     manifest.CPUTemplate,
		Firecracker:     manifest.BOM.Firecracker,
		Jailer:          manifest.BOM.Jailer,
		Kernel:          manifest.BOM.Kernel,
		Rootfs:          manifest.BOM.Rootfs,
		Shim:            manifest.BOM.Shim,
		Agent:           manifest.BOM.Agent,
		Status:          manifest.Status,
		Evidence:        manifest.Evidence,
	}, TargetProfile{Architecture: runtime.GOARCH, CPUTemplate: TargetCPUProfile()}); err != nil {
		return "", fmt.Errorf("restore profile admission failed before artifact restore: %w", err)
	}

	artifactsFD, err := openDirectoryAt(rootFD, "artifacts")
	if err != nil {
		return "", fmt.Errorf("artifact store unavailable: %w", errdefs.ErrFailedPrecondition)
	}
	defer unix.Close(artifactsFD)
	artifactDirFD, err := openDirectoryAt(artifactsFD, hex)
	if err != nil {
		return "", fmt.Errorf("artifact directory unavailable: %w", errdefs.ErrFailedPrecondition)
	}
	defer unix.Close(artifactDirFD)
	if dir, ok := resolveVerifyCache.lookup(verifyCacheKey{root: root, digest: digest}, artifactDirFD); ok {
		// The artifact identity already passed full verification and every
		// file still matches the verified signature; skip re-hashing the
		// memory image on this restore entry point.
		return dir, nil
	}
	if manifest.Source.Workload.GuestID == "" {
		return "", fmt.Errorf("invalid artifact declaration: %w", errdefs.ErrInvalidArgument)
	}
	if err := verifyConfigDumpAt(artifactDirFD, manifest.Source); err != nil {
		return "", fmt.Errorf("invalid restore metadata: %w", err)
	}
	for _, declared := range []struct {
		artifact artifactDeclaration
		name     string
	}{{manifest.Memory, "memory"}, {manifest.State, "state"}} {
		artifact := declared.artifact
		if artifact.Name != declared.name || artifact.Name != filepath.Base(artifact.Name) || !digestPattern.MatchString(artifact.Digest) || artifact.Size <= 0 {
			return "", fmt.Errorf("invalid artifact declaration: %w", errdefs.ErrInvalidArgument)
		}
		if err := verifyFileAt(artifactDirFD, artifact.Name, artifact.Size, artifact.Digest); err != nil {
			return "", fmt.Errorf("invalid restore artifact: %w", err)
		}
	}

	artifactDir := filepath.Join(root, "artifacts", hex)
	resolveVerifyCache.store(verifyCacheKey{root: root, digest: digest}, artifactDir, artifactDirFD)
	return artifactDir, nil
}

func readManifestAt(dirFD int, name, digest string) ([]byte, error) {
	fd, err := unix.Openat(dirFD, name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("artifact unavailable: %w", errdefs.ErrFailedPrecondition)
	}
	f := os.NewFile(uintptr(fd), "restore-manifest")
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxManifestBytes {
		return nil, fmt.Errorf("invalid artifact file: %w", errdefs.ErrInvalidArgument)
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxManifestBytes+1))
	if err != nil || len(raw) > maxManifestBytes || fmt.Sprintf("sha256:%x", sha256.Sum256(raw)) != digest {
		return nil, fmt.Errorf("artifact integrity failure: %w", errdefs.ErrInvalidArgument)
	}
	return raw, nil
}

func verifyConfigDumpAt(dirFD int, source restoreSource) error {
	fd, err := unix.Openat(dirFD, "config.dump", unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return fmt.Errorf("metadata unavailable: %w", errdefs.ErrFailedPrecondition)
	}
	f := os.NewFile(uintptr(fd), "config.dump")
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxConfigDumpBytes {
		return fmt.Errorf("invalid metadata file: %w", errdefs.ErrInvalidArgument)
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxConfigDumpBytes+1))
	if err != nil || len(raw) == 0 || len(raw) > maxConfigDumpBytes {
		return fmt.Errorf("invalid metadata file: %w", errdefs.ErrInvalidArgument)
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	if err := readShape(d, configDumpShape); err != nil {
		return fmt.Errorf("invalid metadata JSON: %w", errdefs.ErrInvalidArgument)
	}
	if _, err := d.Token(); err != io.EOF {
		return fmt.Errorf("invalid metadata JSON: %w", errdefs.ErrInvalidArgument)
	}
	var config restoreConfigDump
	if err := json.Unmarshal(raw, &config); err != nil || config.ID != source.Workload.GuestID || config.Name != source.Workload.GuestID || config.Source != source {
		return fmt.Errorf("metadata identity mismatch: %w", errdefs.ErrInvalidArgument)
	}
	return nil
}

func verifyFileAt(dirFD int, name string, declaredSize int64, digest string) error {
	fd, err := unix.Openat(dirFD, name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return fmt.Errorf("artifact unavailable: %w", errdefs.ErrFailedPrecondition)
	}
	f := os.NewFile(uintptr(fd), "restore-artifact")
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() != declaredSize {
		return fmt.Errorf("invalid artifact file: %w", errdefs.ErrInvalidArgument)
	}
	h := sha256.New()
	if n, err := io.CopyN(h, f, declaredSize); err != nil || n != declaredSize {
		return fmt.Errorf("artifact integrity failure: %w", errdefs.ErrInvalidArgument)
	}
	var extra [1]byte
	if n, err := f.Read(extra[:]); n != 0 || err != io.EOF {
		return fmt.Errorf("artifact integrity failure: %w", errdefs.ErrInvalidArgument)
	}
	if fmt.Sprintf("sha256:%x", h.Sum(nil)) != digest {
		return fmt.Errorf("artifact integrity failure: %w", errdefs.ErrInvalidArgument)
	}
	return nil
}

func openDirectoryAt(parent int, name string) (int, error) {
	return unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
}

func openRoot(root string) (int, error) {
	if !filepath.IsAbs(root) || filepath.Clean(root) != root {
		return -1, errors.New("invalid store root")
	}
	fd, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	for part := range strings.SplitSeq(strings.TrimPrefix(filepath.ToSlash(root), "/"), "/") {
		if part == "" {
			continue
		}
		next, err := openDirectoryAt(fd, part)
		unix.Close(fd)
		if err != nil {
			return -1, err
		}
		fd = next
	}
	return fd, nil
}
