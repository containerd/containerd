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

package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/containerd/containerd/v2/internal/cri/server/podoperation"

	"golang.org/x/sys/unix"
)

const (
	podCheckpointLogsDirectory      = "cri-logs"
	podCheckpointLogsManifest       = "manifest.json"
	podCheckpointLogsVersion        = 1
	maxPodCheckpointLogContainers   = 1024
	maxPodCheckpointLogManifestSize = 4 << 20
	maxPodCheckpointLogSize         = 1 << 40
)

type podCheckpointLogSource struct {
	Name   string
	Reader io.Reader
	Size   int64
}

type podCheckpointLogEntry struct {
	Name   string `json:"name"`
	File   string `json:"file"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type podCheckpointLogManifest struct {
	Version    int                     `json:"version"`
	Containers []podCheckpointLogEntry `json:"containers"`
}

// podCheckpointLogsArchive stages CRI-owned data outside the backend's initially
// empty output directory. Publication is separate from capturing the log prefix.
type podCheckpointLogsArchive struct {
	files          map[string]*os.File
	manifestData   []byte
	manifest       podCheckpointLogManifest
	output         *os.File
	publishedInfo  os.FileInfo
	publishedFiles map[string]os.FileInfo
}

func stagePodCheckpointLogs(ctx context.Context, output *os.File, sources []podCheckpointLogSource) (_ *podCheckpointLogsArchive, retErr error) {
	if len(sources) == 0 || len(sources) > maxPodCheckpointLogContainers {
		return nil, fmt.Errorf("checkpoint log selection has %d containers; expected 1 to %d", len(sources), maxPodCheckpointLogContainers)
	}
	archive := &podCheckpointLogsArchive{files: make(map[string]*os.File, len(sources)), manifest: podCheckpointLogManifest{Version: podCheckpointLogsVersion}}
	defer func() {
		if retErr != nil {
			retErr = errors.Join(retErr, archive.Close())
		}
	}()
	seen := make(map[string]struct{}, len(sources))
	for _, source := range sources {
		if source.Name == "" {
			return nil, errors.New("checkpoint log container name is empty")
		}
		if _, ok := seen[source.Name]; ok {
			return nil, fmt.Errorf("duplicate checkpoint log container %q", source.Name)
		}
		seen[source.Name] = struct{}{}
		if source.Size < 0 || source.Size > maxPodCheckpointLogSize || source.Reader == nil && source.Size != 0 {
			return nil, fmt.Errorf("checkpoint log container %q has invalid size %d", source.Name, source.Size)
		}
		entry := podCheckpointLogEntry{Name: source.Name, File: podCheckpointLogFileName(source.Name), Size: source.Size}
		name := ".checkpoint-log-" + rand.Text()
		fd, err := unix.Openat(int(output.Fd()), name, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0600)
		if err != nil {
			return nil, fmt.Errorf("stage checkpoint log for container %q: %w", source.Name, err)
		}
		// Anonymous staging survives until publication, but needs no crash
		// cleanup registry: closing the daemon's descriptors releases it.
		file := os.NewFile(uintptr(fd), name)
		if err := unix.Unlinkat(int(output.Fd()), name, 0); err != nil {
			return nil, errors.Join(err, file.Close())
		}
		archive.files[entry.File] = file
		hash := sha256.New()
		err = copyPodCheckpointLog(ctx, io.MultiWriter(file, hash), source.Reader, source.Size)
		if err == nil {
			err = file.Sync()
		}
		if err != nil {
			return nil, fmt.Errorf("stage checkpoint log for container %q: %w", source.Name, err)
		}
		entry.SHA256 = hex.EncodeToString(hash.Sum(nil))
		archive.manifest.Containers = append(archive.manifest.Containers, entry)
	}
	data, err := json.Marshal(archive.manifest)
	if err != nil {
		return nil, err
	}
	if len(data) > maxPodCheckpointLogManifestSize {
		return nil, errors.New("checkpoint log manifest exceeds size limit")
	}
	archive.manifestData = data
	return archive, nil
}

func podCheckpointLogFileName(name string) string {
	return fmt.Sprintf("%x.log", sha256.Sum256([]byte(name)))
}

func openPodCheckpointLogDirectory(path string) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, fmt.Errorf("open checkpoint log directory %q: %w", path, err)
	}
	return os.NewFile(uintptr(fd), path), nil
}

// openPodCheckpointLogOutput pins the output before native work so publication
// cannot accidentally follow a replacement of the caller's pathname.
func openPodCheckpointLogOutput(path string) (*os.File, error) {
	directory, err := openPodCheckpointLogDirectory(path)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(directory.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		directory.Close()
		return nil, fmt.Errorf("lock checkpoint output: %w", err)
	}
	names, err := directory.Readdirnames(1)
	if err != nil && !errors.Is(err, io.EOF) {
		directory.Close()
		return nil, err
	}
	if len(names) != 0 {
		directory.Close()
		return nil, errors.New("checkpoint output directory must be empty")
	}
	return directory, nil
}

// Keep the runtime output private until both the backend and CRI logs are durable.
const publishedPodCheckpoint = "containerd-checkpoint"
const podCheckpointStagePrefix = ".containerd-checkpoint-"

func stagePodCheckpointOutput(ctx context.Context, parent *os.File) (*os.File, error) {
	var st unix.Stat_t
	if err := unix.Fstat(int(parent.Fd()), &st); err != nil {
		return nil, err
	}
	output := podoperation.CheckpointOutput{Path: parent.Name(), Device: st.Dev, ParentInode: st.Ino, StageName: podCheckpointStagePrefix + rand.Text()}
	if err := podoperation.SetCheckpointOutput(ctx, output); err != nil {
		return nil, err
	}
	if err := unix.Mkdirat(int(parent.Fd()), output.StageName, 0700); err != nil {
		return nil, err
	}
	stage, err := openPodCheckpointLogDirectoryAt(parent, output.StageName)
	if err != nil {
		return nil, err
	}
	if err := unix.Fstat(int(stage.Fd()), &st); err != nil {
		stage.Close()
		return nil, err
	}
	output.StageInode = st.Ino
	if err := podoperation.SetCheckpointOutput(ctx, output); err != nil {
		stage.Close()
		return nil, err
	}
	if err := parent.Sync(); err != nil {
		stage.Close()
		return nil, err
	}
	return stage, nil
}

func publishPodCheckpointOutput(parent, stage *os.File) error {
	if err := verifyPodCheckpointLogOutput(parent); err != nil {
		return err
	}
	if err := verifyPodCheckpointLogOutput(stage); err != nil {
		return err
	}
	if err := stage.Sync(); err != nil {
		return err
	}
	fd := int(parent.Fd())
	if err := unix.Renameat2(fd, filepath.Base(stage.Name()), fd, publishedPodCheckpoint, unix.RENAME_NOREPLACE); err != nil {
		return fmt.Errorf("publish complete Pod checkpoint: %w", err)
	}
	if err := parent.Sync(); err != nil {
		return err
	}
	return verifyPodCheckpointLogOutput(parent)
}

// Earlier archives have their CRI logs and backend files directly in the caller's directory.
func publishedPodCheckpointPath(path string) (string, error) {
	parent, err := openPodCheckpointLogDirectory(path)
	if err != nil {
		return "", err
	}
	defer parent.Close()
	var st unix.Stat_t
	// Prefer an older flat archive if its backend also uses our directory name.
	if err := unix.Fstatat(int(parent.Fd()), podCheckpointLogsDirectory, &st, unix.AT_SYMLINK_NOFOLLOW); err == nil {
		return path, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	stage, err := openPodCheckpointLogDirectoryAt(parent, publishedPodCheckpoint)
	if errors.Is(err, os.ErrNotExist) {
		return path, nil
	}
	if err != nil {
		return "", err
	}
	return stage.Name(), stage.Close()
}

func removePodCheckpointStage(output *podoperation.CheckpointOutput) error {
	if output == nil {
		return nil
	}
	if !filepath.IsAbs(output.Path) || filepath.Base(output.StageName) != output.StageName || !strings.HasPrefix(output.StageName, podCheckpointStagePrefix) || output.ParentInode == 0 {
		return errors.New("invalid checkpoint output journal")
	}
	parent, err := openPodCheckpointLogDirectory(output.Path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer parent.Close()
	fd := int(parent.Fd())
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	if st.Dev != output.Device || st.Ino != output.ParentInode {
		return nil
	}
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return err
	}
	stage, err := openPodCheckpointLogDirectoryAt(parent, output.StageName)
	if errors.Is(err, os.ErrNotExist) {
		return parent.Sync()
	}
	if err != nil {
		return err
	}
	defer stage.Close()
	if err := unix.Fstat(int(stage.Fd()), &st); err != nil {
		return err
	}
	if st.Dev != output.Device || (output.StageInode != 0 && st.Ino != output.StageInode) {
		return nil
	}
	if output.StageInode != 0 {
		root, err := os.OpenRoot(fmt.Sprintf("/proc/self/fd/%d", stage.Fd()))
		if err != nil {
			return err
		}
		defer root.Close()
		names, err := stage.Readdirnames(-1)
		if err != nil {
			return err
		}
		for _, name := range names {
			if err := root.RemoveAll(name); err != nil {
				return err
			}
		}
	}
	var named unix.Stat_t
	if err := unix.Fstatat(fd, output.StageName, &named, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if st.Dev != named.Dev || st.Ino != named.Ino {
		return nil
	}
	// Before the inode is journaled the backend cannot have written any files.
	if err := unix.Unlinkat(fd, output.StageName, unix.AT_REMOVEDIR); err != nil {
		return err
	}
	return parent.Sync()
}

func (a *podCheckpointLogsArchive) Publish(ctx context.Context, output *os.File) (retErr error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	if a.output != nil {
		return errors.New("checkpoint logs were already published")
	}
	if err := verifyPodCheckpointLogOutput(output); err != nil {
		return err
	}
	fd, err := unix.Dup(int(output.Fd()))
	if err != nil {
		return fmt.Errorf("retain checkpoint output directory: %w", err)
	}
	unix.CloseOnExec(fd)
	parent := os.NewFile(uintptr(fd), output.Name())
	defer func() {
		if a.output == nil {
			retErr = errors.Join(retErr, parent.Close())
		}
	}()
	name := fmt.Sprintf(".cri-logs-%x", randomPodCheckpointLogSuffix())
	if err := unix.Mkdirat(fd, name, 0700); err != nil {
		return fmt.Errorf("create checkpoint log publication directory: %w", err)
	}
	directory, err := openPodCheckpointLogDirectoryAt(parent, name)
	if err != nil {
		_ = unix.Unlinkat(fd, name, unix.AT_REMOVEDIR)
		return err
	}
	defer directory.Close()
	files := make(map[string]os.FileInfo, len(a.manifest.Containers)+1)
	published := false
	defer func() {
		if !published {
			retErr = errors.Join(retErr, removePodCheckpointLogFiles(directory, files))
			retErr = errors.Join(retErr, unix.Unlinkat(fd, name, unix.AT_REMOVEDIR))
		} else if retErr != nil {
			retErr = errors.Join(retErr, a.RemovePublished())
		}
	}()
	for _, entry := range a.manifest.Containers {
		source := io.NewSectionReader(a.files[entry.File], 0, entry.Size)
		if err := writePodCheckpointLogAt(ctx, directory, entry.File, source, entry.Size, files); err != nil {
			return fmt.Errorf("publish checkpoint log file %q: %w", entry.File, err)
		}
	}
	if err := writePodCheckpointLogAt(ctx, directory, podCheckpointLogsManifest, bytes.NewReader(a.manifestData), int64(len(a.manifestData)), files); err != nil {
		return fmt.Errorf("publish checkpoint log manifest: %w", err)
	}
	if err := directory.Sync(); err != nil {
		return err
	}
	info, err := directory.Stat()
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := unix.Renameat2(fd, name, fd, podCheckpointLogsDirectory, unix.RENAME_NOREPLACE); err != nil {
		return fmt.Errorf("publish checkpoint log directory: %w", err)
	}
	published = true
	a.output, a.publishedInfo, a.publishedFiles = parent, info, files
	if err := parent.Sync(); err != nil {
		return fmt.Errorf("sync checkpoint log publication: %w", err)
	}
	if err := verifyPodCheckpointLogOutput(output); err != nil {
		return err
	}
	return ctx.Err()
}

func verifyPodCheckpointLogOutput(output *os.File) error {
	named, err := openPodCheckpointLogDirectory(output.Name())
	if err != nil {
		return fmt.Errorf("checkpoint output directory was replaced: %w", err)
	}
	defer named.Close()
	expected, err := output.Stat()
	if err != nil {
		return err
	}
	actual, err := named.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(expected, actual) {
		return errors.New("checkpoint output directory was replaced")
	}
	return nil
}

func randomPodCheckpointLogSuffix() []byte {
	var suffix [16]byte
	// crypto/rand.Read cannot return an error in supported Go versions.
	_, _ = rand.Read(suffix[:])
	return suffix[:]
}

func writePodCheckpointLogAt(ctx context.Context, directory *os.File, name string, source io.Reader, size int64, owned map[string]os.FileInfo) error {
	fd, err := unix.Openat(int(directory.Fd()), name, unix.O_CREAT|unix.O_EXCL|unix.O_WRONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(fd), name)
	info, err := file.Stat()
	if err == nil {
		owned[name] = info
		err = copyPodCheckpointLog(ctx, file, source, size)
	}
	if err == nil {
		err = file.Sync()
	}
	return errors.Join(err, file.Close())
}

func (a *podCheckpointLogsArchive) RemovePublished() error {
	if a.output == nil {
		return nil
	}
	directory, err := openPodCheckpointLogDirectoryAt(a.output, podCheckpointLogsDirectory)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer directory.Close()
	info, err := directory.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(info, a.publishedInfo) {
		return errors.New("checkpoint log publication directory was replaced")
	}
	if err := removePodCheckpointLogFiles(directory, a.publishedFiles); err != nil {
		return err
	}
	if err := unix.Unlinkat(int(a.output.Fd()), podCheckpointLogsDirectory, unix.AT_REMOVEDIR); err != nil {
		return err
	}
	return a.output.Sync()
}

func (a *podCheckpointLogsArchive) Close() error {
	var err error
	for name, file := range a.files {
		err = errors.Join(err, file.Close())
		delete(a.files, name)
	}
	if a.output != nil {
		err = errors.Join(err, a.output.Close())
		a.output = nil
	}
	return err
}

type podCheckpointLogHistory struct {
	files   map[string]*os.File
	entries map[string]podCheckpointLogEntry
}

func loadPodCheckpointLogs(ctx context.Context, path string, names []string) (_ *podCheckpointLogHistory, retErr error) {
	if len(names) == 0 || len(names) > maxPodCheckpointLogContainers {
		return nil, fmt.Errorf("restore log selection has %d containers; expected 1 to %d", len(names), maxPodCheckpointLogContainers)
	}
	parent, err := openPodCheckpointLogDirectory(path)
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	directory, err := openPodCheckpointLogDirectoryAt(parent, podCheckpointLogsDirectory)
	if err != nil {
		return nil, fmt.Errorf("open checkpoint log history: %w", err)
	}
	defer directory.Close()
	manifestFile, err := openPodCheckpointLogFileAt(directory, podCheckpointLogsManifest, maxPodCheckpointLogManifestSize)
	if err != nil {
		return nil, fmt.Errorf("read checkpoint log manifest: %w", err)
	}
	data, err := io.ReadAll(io.LimitReader(manifestFile, maxPodCheckpointLogManifestSize+1))
	err = errors.Join(err, manifestFile.Close())
	if err != nil {
		return nil, err
	}
	if len(data) > maxPodCheckpointLogManifestSize {
		return nil, errors.New("checkpoint log manifest exceeds size limit")
	}
	var manifest podCheckpointLogManifest
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&manifest); err != nil {
		return nil, fmt.Errorf("decode checkpoint log manifest: %w", err)
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return nil, errors.New("checkpoint log manifest contains trailing data")
	}
	if manifest.Version != podCheckpointLogsVersion {
		return nil, fmt.Errorf("unsupported checkpoint log manifest version %d", manifest.Version)
	}
	if len(manifest.Containers) != len(names) {
		return nil, fmt.Errorf("checkpoint log manifest contains %d containers; restore requires %d", len(manifest.Containers), len(names))
	}
	expected := make(map[string]struct{}, len(names))
	for _, name := range names {
		if name == "" {
			return nil, errors.New("restore log container name is empty")
		}
		if _, ok := expected[name]; ok {
			return nil, fmt.Errorf("duplicate restore log container %q", name)
		}
		expected[name] = struct{}{}
	}
	history := &podCheckpointLogHistory{files: make(map[string]*os.File, len(names)), entries: make(map[string]podCheckpointLogEntry, len(names))}
	defer func() {
		if retErr != nil {
			retErr = errors.Join(retErr, history.Close())
		}
	}()
	for _, entry := range manifest.Containers {
		if _, ok := expected[entry.Name]; !ok {
			return nil, fmt.Errorf("checkpoint log container %q is missing from restore selection", entry.Name)
		}
		if _, ok := history.entries[entry.Name]; ok {
			return nil, fmt.Errorf("duplicate checkpoint log container %q", entry.Name)
		}
		if entry.File != podCheckpointLogFileName(entry.Name) || entry.Size < 0 || entry.Size > maxPodCheckpointLogSize {
			return nil, fmt.Errorf("invalid checkpoint log entry for container %q", entry.Name)
		}
		if decoded, err := hex.DecodeString(entry.SHA256); err != nil || len(decoded) != sha256.Size {
			return nil, fmt.Errorf("invalid checkpoint log checksum for container %q", entry.Name)
		}
		file, err := openPodCheckpointLogFileAt(directory, entry.File, maxPodCheckpointLogSize)
		if err != nil {
			return nil, fmt.Errorf("open checkpoint log for container %q: %w", entry.Name, err)
		}
		history.files[entry.Name], history.entries[entry.Name] = file, entry
		if err := verifyPodCheckpointLog(ctx, file, entry, io.Discard); err != nil {
			return nil, err
		}
	}
	return history, nil
}

func openPodCheckpointLogDirectoryAt(parent *os.File, name string) (*os.File, error) {
	fd, err := unix.Openat(int(parent.Fd()), name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), filepath.Join(parent.Name(), name)), nil
}

func openPodCheckpointLogFileAt(directory *os.File, name string, maxSize int64) (*os.File, error) {
	if name == "" || name == "." || name == ".." || filepath.Base(name) != name {
		return nil, fmt.Errorf("invalid checkpoint log filename %q", name)
	}
	fd, err := unix.Openat(int(directory.Fd()), name, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), name)
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() < 0 || info.Size() > maxSize {
		file.Close()
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("checkpoint log file %q must be regular and at most %d bytes", name, maxSize)
	}
	return file, nil
}

func verifyPodCheckpointLog(ctx context.Context, file *os.File, entry podCheckpointLogEntry, destination io.Writer) error {
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if info.Size() != entry.Size {
		return fmt.Errorf("checkpoint log for container %q has size %d; expected %d", entry.Name, info.Size(), entry.Size)
	}
	hash := sha256.New()
	if err := copyPodCheckpointLog(ctx, io.MultiWriter(destination, hash), io.NewSectionReader(file, 0, entry.Size), entry.Size); err != nil {
		return fmt.Errorf("read checkpoint log for container %q: %w", entry.Name, err)
	}
	if hex.EncodeToString(hash.Sum(nil)) != entry.SHA256 {
		return fmt.Errorf("checkpoint log checksum mismatch for container %q", entry.Name)
	}
	return nil
}

type podRestoredLog struct {
	directory *os.File
	name      string
	ownerPath string
}

// The anchor keeps the restored inode alive until start or container removal, including
// across daemon restart. The owner record is durable before the destination can
// reference that inode.
type podRestoreLogOwner struct {
	Version         int    `json:"version"`
	Destination     string `json:"destination"`
	Anchor          string `json:"anchor"`
	DirectoryDevice uint64 `json:"directoryDevice"`
	DirectoryInode  uint64 `json:"directoryInode"`
	FileDevice      uint64 `json:"fileDevice,omitempty"`
	FileInode       uint64 `json:"fileInode,omitempty"`
	Retired         bool   `json:"retired,omitempty"`
}

func (h *podCheckpointLogHistory) Restore(ctx context.Context, name, destination, ownerPath string) (_ *podRestoredLog, retErr error) {
	entry, ok := h.entries[name]
	if !ok {
		return nil, fmt.Errorf("checkpoint log for container %q is unavailable", name)
	}
	if destination == "" {
		return nil, nil
	}
	if !filepath.IsAbs(destination) || !filepath.IsAbs(ownerPath) {
		return nil, fmt.Errorf("restored container %q log and ownership paths must be absolute", name)
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0755); err != nil {
		return nil, err
	}
	directory, err := openPodCheckpointLogDirectory(filepath.Dir(destination))
	if err != nil {
		return nil, err
	}
	owned := &podRestoredLog{directory: directory, name: filepath.Base(destination), ownerPath: ownerPath}
	defer func() {
		if retErr != nil {
			retErr = errors.Join(retErr, owned.Close())
		}
	}()
	var directoryStat unix.Stat_t
	if err := unix.Fstat(int(directory.Fd()), &directoryStat); err != nil {
		return nil, err
	}
	owner := podRestoreLogOwner{
		Version: 1, Destination: destination,
		Anchor:          fmt.Sprintf(".cri-restore-log-%x", randomPodCheckpointLogSuffix()),
		DirectoryDevice: directoryStat.Dev, DirectoryInode: directoryStat.Ino,
	}
	if err := writePodRestoreLogOwner(ownerPath, owner, false); err != nil {
		return nil, fmt.Errorf("record restored log ownership: %w", err)
	}
	fd, err := unix.Openat(int(directory.Fd()), owner.Anchor, unix.O_CREAT|unix.O_EXCL|unix.O_WRONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0640)
	if err != nil {
		// No file was created. Remove the reservation without interpreting a
		// preexisting anchor as one of this operation's files.
		return nil, errors.Join(err, os.Remove(ownerPath))
	}
	file := os.NewFile(uintptr(fd), owner.Anchor)
	defer func() { retErr = errors.Join(retErr, file.Close()) }()
	defer func() {
		if retErr != nil {
			retErr = errors.Join(retErr, removePodRestoreLogWithAnchor(ownerPath, true, file))
		}
	}()
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return nil, err
	}
	if err := file.Sync(); err != nil {
		return nil, err
	}
	if err := directory.Sync(); err != nil {
		return nil, err
	}
	owner.FileDevice, owner.FileInode = stat.Dev, stat.Ino
	if err := writePodRestoreLogOwner(ownerPath, owner, true); err != nil {
		return nil, fmt.Errorf("record restored log inode: %w", err)
	}
	if err := verifyPodCheckpointLog(ctx, h.files[name], entry, file); err != nil {
		return nil, err
	}
	if err := file.Sync(); err != nil {
		return nil, err
	}
	if err := unix.Linkat(int(directory.Fd()), owner.Anchor, int(directory.Fd()), owned.name, 0); err != nil {
		return nil, fmt.Errorf("install restored log for container %q without replacing existing files: %w", name, err)
	}
	if err := directory.Sync(); err != nil {
		return nil, err
	}
	return owned, nil
}

func writePodRestoreLogOwner(path string, owner podRestoreLogOwner, replace bool) (retErr error) {
	directory, err := openPodCheckpointLogDirectory(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer directory.Close()
	name := fmt.Sprintf(".restore-log-owner-%x", randomPodCheckpointLogSuffix())
	fd, err := unix.Openat(int(directory.Fd()), name, unix.O_CREAT|unix.O_EXCL|unix.O_WRONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(fd), name)
	defer func() {
		retErr = errors.Join(retErr, file.Close())
		if err := unix.Unlinkat(int(directory.Fd()), name, 0); err != nil && !errors.Is(err, os.ErrNotExist) {
			retErr = errors.Join(retErr, err)
		}
	}()
	if err := json.NewEncoder(file).Encode(owner); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if replace {
		if err := unix.Renameat(int(directory.Fd()), name, int(directory.Fd()), filepath.Base(path)); err != nil {
			return err
		}
	} else if err := unix.Linkat(int(directory.Fd()), name, int(directory.Fd()), filepath.Base(path), 0); err != nil {
		return err
	}
	return directory.Sync()
}

func removePodRestoreLog(ownerPath string, removeLog bool) error {
	return removePodRestoreLogWithAnchor(ownerPath, removeLog, nil)
}

func removePodRestoreLogWithAnchor(ownerPath string, removeLog bool, liveAnchor *os.File) (retErr error) {
	parent, err := openPodCheckpointLogDirectory(filepath.Dir(ownerPath))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer parent.Close()
	file, err := openPodCheckpointLogFileAt(parent, filepath.Base(ownerPath), 64<<10)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read restored log ownership: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	var owner podRestoreLogOwner
	decoder := json.NewDecoder(io.LimitReader(file, (64<<10)+1))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&owner); err != nil {
		return fmt.Errorf("decode restored log ownership: %w", err)
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return errors.New("restored log ownership contains trailing data")
	}
	const prefix = ".cri-restore-log-"
	if owner.Version != 1 || !filepath.IsAbs(owner.Destination) || len(owner.Anchor) != len(prefix)+32 || owner.Anchor[:len(prefix)] != prefix {
		return errors.New("invalid restored log ownership")
	}
	if _, err := hex.DecodeString(owner.Anchor[len(prefix):]); err != nil {
		return errors.New("invalid restored log ownership anchor")
	}
	directory, err := openPodCheckpointLogDirectory(filepath.Dir(owner.Destination))
	if errors.Is(err, os.ErrNotExist) {
		if err := removePodCheckpointLogFileAt(parent, filepath.Base(ownerPath), info); err != nil {
			return err
		}
		return parent.Sync()
	}
	if err != nil {
		return fmt.Errorf("open owned restored log directory: %w", err)
	}
	defer directory.Close()
	var stat unix.Stat_t
	if err := unix.Fstat(int(directory.Fd()), &stat); err != nil {
		return err
	}
	if stat.Dev != owner.DirectoryDevice || stat.Ino != owner.DirectoryInode {
		return errors.New("owned restored log directory was replaced")
	}
	if owner.FileInode == 0 {
		anchor, err := openPodCheckpointLogFileAt(directory, owner.Anchor, maxPodCheckpointLogSize)
		if err == nil {
			defer anchor.Close()
			// Recovery has no proof for an allocation whose inode journal
			// did not complete. The allocating Restore may still hold that
			// exact file descriptor and can safely undo its own allocation.
			if liveAnchor == nil {
				return errors.New("restored log allocation has incomplete inode ownership")
			}
			var allocated, current unix.Stat_t
			if err := unix.Fstat(int(liveAnchor.Fd()), &allocated); err != nil {
				return err
			}
			if err := unix.Fstat(int(anchor.Fd()), &current); err != nil {
				return err
			}
			if allocated.Dev != current.Dev || allocated.Ino != current.Ino {
				return errors.New("pending restored log anchor differs from the live allocation")
			}
			if err := unix.Unlinkat(int(directory.Fd()), owner.Anchor, 0); err != nil {
				return err
			}
			if err := directory.Sync(); err != nil {
				return err
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	} else {
		if !owner.Retired {
			anchor, err := openPodCheckpointLogFileAt(directory, owner.Anchor, maxPodCheckpointLogSize)
			if err != nil {
				return fmt.Errorf("restored log ownership anchor is unavailable: %w", err)
			}
			// Keep the inode alive while checking and unlinking the destination;
			// a journal's numeric identity alone cannot prevent inode reuse.
			defer anchor.Close()
			var anchorStat unix.Stat_t
			if err := unix.Fstat(int(anchor.Fd()), &anchorStat); err != nil {
				return err
			}
			if anchorStat.Dev != owner.FileDevice || anchorStat.Ino != owner.FileInode {
				return errors.New("restored log ownership anchor was replaced")
			}
			if removeLog {
				if err := unlinkPodRestoreLogInode(directory, filepath.Base(owner.Destination), owner); err != nil {
					return err
				}
			}
			if err := directory.Sync(); err != nil {
				return err
			}
			// Retire destination deletion before releasing the anchor. A crash
			// must not let a stale record delete a subsequently reused inode.
			owner.Retired = true
			if err := writePodRestoreLogOwner(ownerPath, owner, true); err != nil {
				return err
			}
			updated, err := openPodCheckpointLogFileAt(parent, filepath.Base(ownerPath), 64<<10)
			if err != nil {
				return err
			}
			info, err = updated.Stat()
			err = errors.Join(err, updated.Close())
			if err != nil {
				return err
			}
		}
		if err := unlinkPodRestoreLogInode(directory, owner.Anchor, owner); err != nil {
			return err
		}
		if err := directory.Sync(); err != nil {
			return err
		}
	}
	if err := removePodCheckpointLogFileAt(parent, filepath.Base(ownerPath), info); err != nil {
		return err
	}
	return parent.Sync()
}

func unlinkPodRestoreLogInode(directory *os.File, name string, owner podRestoreLogOwner) error {
	var stat unix.Stat_t
	if err := unix.Fstatat(int(directory.Fd()), name, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if stat.Dev != owner.FileDevice || stat.Ino != owner.FileInode {
		// A rotated or replaced destination belongs to the ordinary log
		// lifecycle. It must survive restore rollback.
		return nil
	}
	return unix.Unlinkat(int(directory.Fd()), name, 0)
}

func (h *podCheckpointLogHistory) Close() error {
	var err error
	for name, file := range h.files {
		err = errors.Join(err, file.Close())
		delete(h.files, name)
	}
	return err
}

func (l *podRestoredLog) Remove() error {
	if l == nil || l.directory == nil {
		return nil
	}
	return removePodRestoreLog(l.ownerPath, true)
}

func (l *podRestoredLog) Close() error {
	if l == nil || l.directory == nil {
		return nil
	}
	err := l.directory.Close()
	l.directory = nil
	return err
}

func removePodCheckpointLogFiles(directory *os.File, files map[string]os.FileInfo) error {
	var err error
	for name, info := range files {
		err = errors.Join(err, removePodCheckpointLogFileAt(directory, name, info))
	}
	return err
}

func removePodCheckpointLogFileAt(directory *os.File, name string, expected os.FileInfo) error {
	file, err := openPodCheckpointLogFileAt(directory, name, maxPodCheckpointLogSize)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	info, err := file.Stat()
	err = errors.Join(err, file.Close())
	if err != nil {
		return err
	}
	if !os.SameFile(info, expected) {
		return fmt.Errorf("owned checkpoint log file %q was replaced", name)
	}
	return unix.Unlinkat(int(directory.Fd()), name, 0)
}

func copyPodCheckpointLog(ctx context.Context, destination io.Writer, source io.Reader, size int64) error {
	buffer := make([]byte, 32<<10)
	for size > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		chunk := min(int64(len(buffer)), size)
		n, err := io.ReadFull(source, buffer[:chunk])
		if err != nil {
			return err
		}
		written, err := destination.Write(buffer[:n])
		if err != nil {
			return err
		}
		if written != n {
			return io.ErrShortWrite
		}
		size -= int64(n)
	}
	return ctx.Err()
}
