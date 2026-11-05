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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/containerd/containerd/v2/internal/cri/server/podoperation"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func publishTestPodCheckpointLogs(t *testing.T, logs map[string]string) string {
	t.Helper()
	var sources []podCheckpointLogSource
	for name, data := range logs {
		sources = append(sources, podCheckpointLogSource{Name: name, Reader: strings.NewReader(data), Size: int64(len(data))})
	}
	archive, err := stagePodCheckpointLogs(t.Context(), checkpointLogStagingOutput(t), sources)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, archive.Close()) })
	path := t.TempDir()
	output, err := openPodCheckpointLogOutput(path)
	require.NoError(t, err)
	defer output.Close()
	// Backends write their own opaque artifacts before CRI publishes logs.
	require.NoError(t, os.WriteFile(filepath.Join(path, "native-state"), []byte("opaque"), 0600))
	require.NoError(t, archive.Publish(t.Context(), output))
	return path
}

func TestPodCheckpointLogsRestoreRawHistory(t *testing.T) {
	const app = "2026-11-05T14:00:00.000000000Z stdout F 224\n2026-11-05T14:00:01.000000000Z stderr P partial\n"
	const sidecar = "2026-11-05T14:00:02.000000000Z stderr F sidecar\n"
	checkpoint := publishTestPodCheckpointLogs(t, map[string]string{"app": app, "sidecar": sidecar, "quiet": ""})
	history, err := loadPodCheckpointLogs(t.Context(), checkpoint, []string{"quiet", "sidecar", "app"})
	require.NoError(t, err)
	defer history.Close()
	for name, data := range map[string]string{"app": app, "sidecar": sidecar, "quiet": ""} {
		dir := t.TempDir()
		destination, owner := filepath.Join(dir, "0.log"), filepath.Join(dir, "restore-log.json")
		log, err := history.Restore(t.Context(), name, destination, owner)
		require.NoError(t, err)
		require.NoError(t, log.Close())
		read, err := os.ReadFile(destination)
		require.NoError(t, err)
		assert.Equal(t, data, string(read))
		file, err := os.OpenFile(destination, os.O_APPEND|os.O_WRONLY, 0600)
		require.NoError(t, err)
		_, err = io.WriteString(file, "2026-11-05T14:00:03.000000000Z stdout F 225\n")
		require.NoError(t, err)
		require.NoError(t, file.Close())
		read, err = os.ReadFile(destination)
		require.NoError(t, err)
		assert.Equal(t, data+"2026-11-05T14:00:03.000000000Z stdout F 225\n", string(read))
		// Closing the transient handle leaves durable cleanup ownership.
		require.FileExists(t, owner)
		require.NoError(t, removePodRestoreLog(owner, false))
		require.FileExists(t, destination)
		require.NoFileExists(t, owner)
		anchors, err := filepath.Glob(filepath.Join(dir, ".cri-restore-log-*"))
		require.NoError(t, err)
		assert.Empty(t, anchors)
	}
}

func TestPodCheckpointLogsPreserveExistingDestination(t *testing.T) {
	checkpoint := publishTestPodCheckpointLogs(t, map[string]string{"app": "history\n"})
	history, err := loadPodCheckpointLogs(t.Context(), checkpoint, []string{"app"})
	require.NoError(t, err)
	defer history.Close()
	dir := t.TempDir()
	destination, owner := filepath.Join(dir, "0.log"), filepath.Join(dir, "restore-log.json")
	require.NoError(t, os.WriteFile(destination, []byte("existing\n"), 0600))
	_, err = history.Restore(t.Context(), "app", destination, owner)
	require.ErrorIs(t, err, os.ErrExist)
	read, err := os.ReadFile(destination)
	require.NoError(t, err)
	assert.Equal(t, "existing\n", string(read))
	require.NoFileExists(t, owner)
	anchors, err := filepath.Glob(filepath.Join(dir, ".cri-restore-log-*"))
	require.NoError(t, err)
	assert.Empty(t, anchors)
}

func TestPodCheckpointLogsRollbackAndRetry(t *testing.T) {
	checkpoint := publishTestPodCheckpointLogs(t, map[string]string{"app": "history\n"})
	history, err := loadPodCheckpointLogs(t.Context(), checkpoint, []string{"app"})
	require.NoError(t, err)
	defer history.Close()
	dir := t.TempDir()
	destination, owner := filepath.Join(dir, "0.log"), filepath.Join(dir, "restore-log.json")
	for range 2 {
		log, err := history.Restore(t.Context(), "app", destination, owner)
		require.NoError(t, err)
		require.NoError(t, log.Close())
		require.NoError(t, removePodRestoreLog(owner, true))
		require.NoFileExists(t, destination)
		require.NoFileExists(t, owner)
		require.NoError(t, removePodRestoreLog(owner, true))
	}
}

func TestPodCheckpointLogsRollbackPreservesReplacement(t *testing.T) {
	checkpoint := publishTestPodCheckpointLogs(t, map[string]string{"app": "history\n"})
	history, err := loadPodCheckpointLogs(t.Context(), checkpoint, []string{"app"})
	require.NoError(t, err)
	defer history.Close()
	dir := t.TempDir()
	destination, owner := filepath.Join(dir, "0.log"), filepath.Join(dir, "restore-log.json")
	log, err := history.Restore(t.Context(), "app", destination, owner)
	require.NoError(t, err)
	require.NoError(t, log.Close())
	require.NoError(t, os.Remove(destination))
	require.NoError(t, os.WriteFile(destination, []byte("replacement\n"), 0600))
	require.NoError(t, removePodRestoreLog(owner, true))
	read, err := os.ReadFile(destination)
	require.NoError(t, err)
	assert.Equal(t, "replacement\n", string(read))
}

func TestPodCheckpointLogsValidateInventory(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*testing.T, string)
	}{
		{name: "missing", mutate: func(t *testing.T, path string) {
			require.NoError(t, os.RemoveAll(filepath.Join(path, podCheckpointLogsDirectory)))
		}},
		{name: "version", mutate: func(t *testing.T, path string) {
			mutateTestPodLogManifest(t, path, func(m *podCheckpointLogManifest) { m.Version++ })
		}},
		{name: "name", mutate: func(t *testing.T, path string) {
			mutateTestPodLogManifest(t, path, func(m *podCheckpointLogManifest) { m.Containers[0].Name = "other" })
		}},
		{name: "traversal", mutate: func(t *testing.T, path string) {
			mutateTestPodLogManifest(t, path, func(m *podCheckpointLogManifest) { m.Containers[0].File = "../native-state" })
		}},
		{name: "negative size", mutate: func(t *testing.T, path string) {
			mutateTestPodLogManifest(t, path, func(m *podCheckpointLogManifest) { m.Containers[0].Size = -1 })
		}},
		{name: "oversized", mutate: func(t *testing.T, path string) {
			mutateTestPodLogManifest(t, path, func(m *podCheckpointLogManifest) { m.Containers[0].Size = maxPodCheckpointLogSize + 1 })
		}},
		{name: "checksum", mutate: func(t *testing.T, path string) {
			require.NoError(t, os.WriteFile(filepath.Join(path, podCheckpointLogsDirectory, podCheckpointLogFileName("app")), []byte("changed\n"), 0600))
		}},
		{name: "truncated", mutate: func(t *testing.T, path string) {
			require.NoError(t, os.Truncate(filepath.Join(path, podCheckpointLogsDirectory, podCheckpointLogFileName("app")), 1))
		}},
		{name: "symlink", mutate: func(t *testing.T, path string) {
			name := filepath.Join(path, podCheckpointLogsDirectory, podCheckpointLogFileName("app"))
			require.NoError(t, os.Remove(name))
			require.NoError(t, os.Symlink("../native-state", name))
		}},
		{name: "fifo", mutate: func(t *testing.T, path string) {
			name := filepath.Join(path, podCheckpointLogsDirectory, podCheckpointLogFileName("app"))
			require.NoError(t, os.Remove(name))
			require.NoError(t, unix.Mkfifo(name, 0600))
		}},
		{name: "duplicate", mutate: func(t *testing.T, path string) {
			mutateTestPodLogManifest(t, path, func(m *podCheckpointLogManifest) { m.Containers = append(m.Containers, m.Containers[0]) })
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := publishTestPodCheckpointLogs(t, map[string]string{"app": "history\n"})
			test.mutate(t, path)
			_, err := loadPodCheckpointLogs(t.Context(), path, []string{"app"})
			require.Error(t, err)
		})
	}
}

func mutateTestPodLogManifest(t *testing.T, path string, mutate func(*podCheckpointLogManifest)) {
	t.Helper()
	path = filepath.Join(path, podCheckpointLogsDirectory, podCheckpointLogsManifest)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var manifest podCheckpointLogManifest
	require.NoError(t, json.Unmarshal(data, &manifest))
	mutate(&manifest)
	data, err = json.Marshal(manifest)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0600))
}

func TestPodCheckpointLogsRecheckBeforeRestore(t *testing.T) {
	checkpoint := publishTestPodCheckpointLogs(t, map[string]string{"app": "history\n"})
	history, err := loadPodCheckpointLogs(t.Context(), checkpoint, []string{"app"})
	require.NoError(t, err)
	defer history.Close()
	require.NoError(t, os.WriteFile(filepath.Join(checkpoint, podCheckpointLogsDirectory, podCheckpointLogFileName("app")), []byte("changed\n"), 0600))
	dir := t.TempDir()
	_, err = history.Restore(t.Context(), "app", filepath.Join(dir, "0.log"), filepath.Join(dir, "restore-log.json"))
	require.ErrorContains(t, err, "checksum")
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestPodCheckpointLogsRequireExistingOutput(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "missing")
	_, err := openPodCheckpointLogOutput(filepath.Join(parent, "checkpoint"))
	require.ErrorIs(t, err, os.ErrNotExist)
	require.NoDirExists(t, parent)
}

func TestPodCheckpointLogsRejectsReplacedOutput(t *testing.T) {
	archive, err := stagePodCheckpointLogs(t.Context(), checkpointLogStagingOutput(t), []podCheckpointLogSource{{Name: "app", Reader: strings.NewReader("history\n"), Size: 8}})
	require.NoError(t, err)
	defer archive.Close()
	base := t.TempDir()
	path := filepath.Join(base, "checkpoint")
	require.NoError(t, os.Mkdir(path, 0700))
	output, err := openPodCheckpointLogOutput(path)
	require.NoError(t, err)
	defer output.Close()
	renamed := filepath.Join(base, "renamed")
	require.NoError(t, os.Rename(path, renamed))
	require.NoError(t, os.Mkdir(path, 0700))
	require.ErrorContains(t, archive.Publish(t.Context(), output), "replaced")
	require.NoDirExists(t, filepath.Join(path, podCheckpointLogsDirectory))
	require.NoDirExists(t, filepath.Join(renamed, podCheckpointLogsDirectory))
}

func TestPodCheckpointLogsRejectCancellationAndShortInput(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := stagePodCheckpointLogs(ctx, checkpointLogStagingOutput(t), []podCheckpointLogSource{{Name: "app", Reader: strings.NewReader("history\n"), Size: 8}})
	require.ErrorIs(t, err, context.Canceled)
	_, err = stagePodCheckpointLogs(t.Context(), checkpointLogStagingOutput(t), []podCheckpointLogSource{{Name: "app", Reader: strings.NewReader("short"), Size: 8}})
	require.True(t, errors.Is(err, io.ErrUnexpectedEOF))
	output, err := openPodCheckpointLogOutput(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, output.Close())
}

func TestPodCheckpointLogsCreateDestinationParent(t *testing.T) {
	checkpoint := publishTestPodCheckpointLogs(t, map[string]string{"app": "history\n"})
	history, err := loadPodCheckpointLogs(t.Context(), checkpoint, []string{"app"})
	require.NoError(t, err)
	defer history.Close()
	dir := t.TempDir()
	destination, owner := filepath.Join(dir, "new-pod", "app", "0.log"), filepath.Join(dir, "restore-log.json")
	log, err := history.Restore(t.Context(), "app", destination, owner)
	require.NoError(t, err)
	require.NoError(t, log.Close())
	require.FileExists(t, destination)
	require.NoError(t, os.RemoveAll(filepath.Dir(destination)))
	require.NoError(t, removePodRestoreLog(owner, true))
	require.NoFileExists(t, owner)
}

func TestPodCheckpointLogsCanceledRestoreCleansOwnership(t *testing.T) {
	checkpoint := publishTestPodCheckpointLogs(t, map[string]string{"app": "history\n"})
	history, err := loadPodCheckpointLogs(t.Context(), checkpoint, []string{"app"})
	require.NoError(t, err)
	defer history.Close()
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = history.Restore(ctx, "app", filepath.Join(dir, "0.log"), filepath.Join(dir, "restore-log.json"))
	require.ErrorIs(t, err, context.Canceled)
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, files)
}

func TestPodCheckpointLogsRejectSymlinkDestination(t *testing.T) {
	checkpoint := publishTestPodCheckpointLogs(t, map[string]string{"app": "history\n"})
	history, err := loadPodCheckpointLogs(t.Context(), checkpoint, []string{"app"})
	require.NoError(t, err)
	defer history.Close()
	dir := t.TempDir()
	target, destination := filepath.Join(dir, "other.log"), filepath.Join(dir, "0.log")
	require.NoError(t, os.WriteFile(target, []byte("other\n"), 0600))
	require.NoError(t, os.Symlink(target, destination))
	_, err = history.Restore(t.Context(), "app", destination, filepath.Join(dir, "restore-log.json"))
	require.ErrorIs(t, err, os.ErrExist)
	read, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, "other\n", string(read))
}

func TestPodCheckpointLogsPendingAndRetiredOwnership(t *testing.T) {
	for _, retired := range []bool{false, true} {
		t.Run(fmt.Sprint(retired), func(t *testing.T) {
			checkpoint := publishTestPodCheckpointLogs(t, map[string]string{"app": "history\n"})
			history, err := loadPodCheckpointLogs(t.Context(), checkpoint, []string{"app"})
			require.NoError(t, err)
			defer history.Close()
			dir := t.TempDir()
			destination, marker := filepath.Join(dir, "0.log"), filepath.Join(dir, "restore-log.json")
			log, err := history.Restore(t.Context(), "app", destination, marker)
			require.NoError(t, err)
			require.NoError(t, log.Close())
			data, err := os.ReadFile(marker)
			require.NoError(t, err)
			var owner podRestoreLogOwner
			require.NoError(t, json.Unmarshal(data, &owner))
			if retired {
				owner.Retired = true
			} else {
				owner.FileDevice, owner.FileInode = 0, 0
			}
			require.NoError(t, writePodRestoreLogOwner(marker, owner, true))
			err = removePodRestoreLog(marker, true)
			if retired {
				require.NoError(t, err)
				require.NoFileExists(t, marker)
				require.NoFileExists(t, filepath.Join(dir, owner.Anchor))
			} else {
				require.ErrorContains(t, err, "incomplete inode ownership")
				require.FileExists(t, marker)
				require.FileExists(t, filepath.Join(dir, owner.Anchor))
			}
			require.FileExists(t, destination)
		})
	}
}

func TestPodCheckpointLogsMatchOrdinaryLogPermissions(t *testing.T) {
	checkpoint := publishTestPodCheckpointLogs(t, map[string]string{"app": "history\n"})
	history, err := loadPodCheckpointLogs(t.Context(), checkpoint, []string{"app"})
	require.NoError(t, err)
	defer history.Close()
	dir := t.TempDir()
	ordinary, err := openLogFile(filepath.Join(dir, "ordinary.log"))
	require.NoError(t, err)
	ordinaryInfo, err := ordinary.Stat()
	require.NoError(t, err)
	require.NoError(t, ordinary.Close())
	destination := filepath.Join(dir, "restored.log")
	log, err := history.Restore(t.Context(), "app", destination, filepath.Join(dir, "restore-log.json"))
	require.NoError(t, err)
	require.NoError(t, log.Close())
	restoredInfo, err := os.Stat(destination)
	require.NoError(t, err)
	assert.Equal(t, ordinaryInfo.Mode().Perm(), restoredInfo.Mode().Perm())
}

func TestPodCheckpointLogsMissingAnchorCannotAuthorizeDeletion(t *testing.T) {
	checkpoint := publishTestPodCheckpointLogs(t, map[string]string{"app": "history\n"})
	history, err := loadPodCheckpointLogs(t.Context(), checkpoint, []string{"app"})
	require.NoError(t, err)
	defer history.Close()
	dir := t.TempDir()
	destination, marker := filepath.Join(dir, "0.log"), filepath.Join(dir, "restore-log.json")
	log, err := history.Restore(t.Context(), "app", destination, marker)
	require.NoError(t, err)
	require.NoError(t, log.Close())
	data, err := os.ReadFile(marker)
	require.NoError(t, err)
	var owner podRestoreLogOwner
	require.NoError(t, json.Unmarshal(data, &owner))
	require.NoError(t, os.Remove(filepath.Join(dir, owner.Anchor)))
	require.NoError(t, os.Remove(destination))
	require.NoError(t, os.WriteFile(destination, []byte("replacement\n"), 0600))
	var stat unix.Stat_t
	require.NoError(t, unix.Stat(destination, &stat))
	// Model reuse of the recorded inode after the anchor disappeared. A
	// numeric match must not authorize deleting an unrelated destination.
	owner.FileDevice, owner.FileInode = stat.Dev, stat.Ino
	require.NoError(t, writePodRestoreLogOwner(marker, owner, true))
	require.ErrorContains(t, removePodRestoreLog(marker, true), "anchor")
	read, err := os.ReadFile(destination)
	require.NoError(t, err)
	assert.Equal(t, "replacement\n", string(read))
	require.FileExists(t, marker)
}

func TestPodCheckpointLogsPendingCleanupRequiresLiveAllocation(t *testing.T) {
	for _, proof := range []string{"recovery", "live", "mismatch"} {
		t.Run(proof, func(t *testing.T) {
			checkpoint := publishTestPodCheckpointLogs(t, map[string]string{"app": "history\n"})
			history, err := loadPodCheckpointLogs(t.Context(), checkpoint, []string{"app"})
			require.NoError(t, err)
			defer history.Close()
			dir := t.TempDir()
			destination, marker := filepath.Join(dir, "0.log"), filepath.Join(dir, "restore-log.json")
			log, err := history.Restore(t.Context(), "app", destination, marker)
			require.NoError(t, err)
			require.NoError(t, log.Close())
			data, err := os.ReadFile(marker)
			require.NoError(t, err)
			var owner podRestoreLogOwner
			require.NoError(t, json.Unmarshal(data, &owner))
			anchorPath := filepath.Join(dir, owner.Anchor)
			var live *os.File
			switch proof {
			case "live":
				live, err = os.Open(anchorPath)
				require.NoError(t, err)
				defer live.Close()
			case "mismatch":
				live, err = os.CreateTemp(dir, "unrelated-*")
				require.NoError(t, err)
				defer live.Close()
			}
			owner.FileDevice, owner.FileInode = 0, 0
			require.NoError(t, writePodRestoreLogOwner(marker, owner, true))
			err = removePodRestoreLogWithAnchor(marker, true, live)
			if proof == "live" {
				require.NoError(t, err)
				require.NoFileExists(t, marker)
				require.NoFileExists(t, anchorPath)
			} else {
				require.Error(t, err)
				require.FileExists(t, marker)
				require.FileExists(t, anchorPath)
			}
			// A pending journal never authorizes destination deletion.
			require.FileExists(t, destination)
		})
	}
}

func checkpointLogStagingOutput(t *testing.T) *os.File {
	t.Helper()
	output, err := os.Open(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { output.Close() })
	return output
}

func TestPodCheckpointLogStagingUsesOutputFilesystem(t *testing.T) {
	// A different device makes a fallback to the host temporary directory visible.
	path, err := os.MkdirTemp("/dev/shm", "checkpoint-log-storage-")
	if err != nil {
		t.Skipf("separate temporary filesystem unavailable: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(path) })
	output, err := os.Open(path)
	require.NoError(t, err)
	defer output.Close()
	archive, err := stagePodCheckpointLogs(t.Context(), output, []podCheckpointLogSource{{Name: "app", Reader: strings.NewReader("history"), Size: 7}})
	require.NoError(t, err)
	defer archive.Close()
	var outputStat, stagedStat unix.Stat_t
	require.NoError(t, unix.Fstat(int(output.Fd()), &outputStat))
	for _, file := range archive.files {
		require.NoError(t, unix.Fstat(int(file.Fd()), &stagedStat))
		require.Equal(t, outputStat.Dev, stagedStat.Dev, "staging must be charged to the output filesystem")
		require.Zero(t, stagedStat.Nlink, "anonymous staging must disappear on daemon exit")
	}
	entries, err := os.ReadDir(path)
	require.NoError(t, err)
	require.Empty(t, entries, "backend still receives an empty output directory")
}

func TestInterruptedCheckpointPublication(t *testing.T) {
	for _, replace := range []bool{false, true} {
		t.Run(fmt.Sprintf("replaced=%t", replace), func(t *testing.T) {
			dir := t.TempDir()
			manager, err := podoperation.New(t.TempDir(), "boot")
			require.NoError(t, err)
			injected := errors.New("log publication interrupted")
			_, err = manager.Run(t.Context(), 1, "capture", "request", func(ctx context.Context) ([]byte, error) {
				parent, err := openPodCheckpointLogOutput(dir)
				require.NoError(t, err)
				defer parent.Close()
				stage, err := stagePodCheckpointOutput(ctx, parent)
				require.NoError(t, err)
				defer stage.Close()
				require.NoError(t, os.WriteFile(filepath.Join(stage.Name(), "checkpoint-manifest.json"), []byte("{}"), 0600))
				// A completed backend manifest by itself is private to this operation.
				require.NoDirExists(t, filepath.Join(dir, publishedPodCheckpoint))
				return nil, injected
			})
			require.ErrorIs(t, err, injected)
			require.NoError(t, manager.Quiesce(t.Context(), 1, "capture", func(context.Context, podoperation.Record) error { return nil }))
			reopened, err := podoperation.New(manager.StateDirectory(), "boot")
			require.NoError(t, err)
			records := reopened.RecoveryRecords()
			require.Len(t, records, 1)
			require.False(t, records[0].QuiesceOnly())
			owned := records[0].Output
			require.NotNil(t, owned)
			stage := filepath.Join(dir, owned.StageName)
			if replace {
				require.NoError(t, os.Rename(stage, stage+".old"))
				require.NoError(t, os.Mkdir(stage, 0700))
				require.NoError(t, os.WriteFile(filepath.Join(stage, "unrelated"), nil, 0600))
			}
			require.NoError(t, removePodCheckpointStage(owned))
			require.NoError(t, removePodCheckpointStage(owned))
			if replace {
				require.FileExists(t, filepath.Join(stage, "unrelated"))
			} else {
				output, err := openPodCheckpointLogOutput(dir)
				require.NoError(t, err)
				require.NoError(t, output.Close())
			}
		})
	}
}

func TestFlatCheckpointWithBackendSubdirectory(t *testing.T) {
	dir := publishTestPodCheckpointLogs(t, map[string]string{"app": "history"})
	require.NoError(t, os.Mkdir(filepath.Join(dir, publishedPodCheckpoint), 0700))
	path, err := publishedPodCheckpointPath(dir)
	require.NoError(t, err)
	require.Equal(t, dir, path)
}
