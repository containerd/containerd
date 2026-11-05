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
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/containerd/containerd/v2/core/sandbox"
	containerstore "github.com/containerd/containerd/v2/internal/cri/store/container"
	"github.com/stretchr/testify/require"
)

func TestRestorePodResourcesSeedsLogsBeforePreparingTasks(t *testing.T) {
	request := restoreTransactionRequest(t)
	request.CheckpointPath = t.TempDir()
	options, err := restoreOptionsFromCRI(request)
	require.NoError(t, err)
	histories := map[string]string{
		"app":     "2026-11-05T10:00:00Z stdout F 224\n",
		"sidecar": "2026-11-05T10:00:00Z stderr P partial\n",
	}
	var sources []podCheckpointLogSource
	for name, records := range histories {
		sources = append(sources, podCheckpointLogSource{Name: name, Reader: strings.NewReader(records), Size: int64(len(records))})
	}
	archive, err := stagePodCheckpointLogs(t.Context(), checkpointLogStagingOutput(t), sources)
	require.NoError(t, err)
	defer archive.Close()
	output, err := openPodCheckpointLogOutput(request.CheckpointPath)
	require.NoError(t, err)
	defer output.Close()
	require.NoError(t, archive.Publish(t.Context(), output))
	history, err := loadPodCheckpointLogs(t.Context(), request.CheckpointPath, []string{"app", "sidecar"})
	require.NoError(t, err)
	defer history.Close()
	operations := &restoreOperationsStub{
		containerIDs: []string{"new-app", "new-sidecar"},
		logPaths: map[string]string{
			"new-app":     filepath.Join(t.TempDir(), "app", "0.log"),
			"new-sidecar": filepath.Join(t.TempDir(), "sidecar", "0.log"),
		},
		logOwnerPaths: map[string]string{
			"new-app":     filepath.Join(t.TempDir(), "restore-log.json"),
			"new-sidecar": filepath.Join(t.TempDir(), "restore-log.json"),
		},
	}
	const resumed = "2026-11-05T11:00:00Z stdout F resumed\n"
	operations.onPrepare = func(id string) error {
		got, err := os.ReadFile(operations.logPaths[id])
		require.NoError(t, err)
		require.Equal(t, histories[strings.TrimPrefix(id, "new-")], string(got))
		file, err := openLogFile(operations.logPaths[id])
		require.NoError(t, err)
		_, err = file.WriteString(resumed)
		require.NoError(t, err)
		return file.Close()
	}
	controller := &checkpointControllerStub{restore: func(context.Context, string, sandbox.PodRestoreOptions) (sandbox.PodRestoreResult, error) {
		for _, path := range operations.logPaths {
			_, err := os.Stat(path)
			require.ErrorIs(t, err, os.ErrNotExist)
		}
		return sandbox.PodRestoreResult{RestoredContainers: []sandbox.RestoredContainer{
			{ID: "new-app", Name: "app"}, {ID: "new-sidecar", Name: "sidecar"},
		}}, nil
	}}
	_, err = restorePodResources(t.Context(), request, options, controller, operations, false, history)
	require.NoError(t, err)
	for id, path := range operations.logPaths {
		got, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, histories[strings.TrimPrefix(id, "new-")]+resumed, string(got))
	}
}

func TestRemoveContainerRestoreLogPreservesStartedHistory(t *testing.T) {
	for _, started := range []bool{false, true} {
		t.Run(map[bool]string{false: "never started", true: "started"}[started], func(t *testing.T) {
			cri := newTestCRIService()
			cri.config.RootDir = t.TempDir()
			const records = "2026-11-05T10:00:00Z stdout F 224\n"
			archive, err := stagePodCheckpointLogs(t.Context(), checkpointLogStagingOutput(t), []podCheckpointLogSource{{Name: "app", Reader: strings.NewReader(records), Size: int64(len(records))}})
			require.NoError(t, err)
			defer archive.Close()
			output, err := openPodCheckpointLogOutput(t.TempDir())
			require.NoError(t, err)
			defer output.Close()
			require.NoError(t, archive.Publish(t.Context(), output))
			history, err := loadPodCheckpointLogs(t.Context(), output.Name(), []string{"app"})
			require.NoError(t, err)
			defer history.Close()
			path := filepath.Join(t.TempDir(), "0.log")
			status := containerstore.Status{CreatedAt: 1}
			if started {
				status.StartedAt = 2
			}
			container, err := containerstore.NewContainer(containerstore.Metadata{ID: "restored", LogPath: path}, containerstore.WithFakeStatus(status))
			require.NoError(t, err)
			require.NoError(t, cri.containerStore.Add(container))
			_, ownerPath, err := cri.containerLogPathsForRestore(container.ID)
			require.NoError(t, err)
			require.NoError(t, os.MkdirAll(filepath.Dir(ownerPath), 0700))
			owned, err := history.Restore(t.Context(), "app", path, ownerPath)
			require.NoError(t, err)
			require.NoError(t, owned.Close())
			require.NoError(t, cri.removeContainerRestoreLog(container))
			got, err := os.ReadFile(path)
			if started {
				require.NoError(t, err)
				require.Equal(t, records, string(got))
			} else {
				require.ErrorIs(t, err, os.ErrNotExist)
			}
			_, err = os.Stat(ownerPath)
			require.ErrorIs(t, err, os.ErrNotExist)
			require.NoError(t, cri.removeContainerRestoreLog(container))
		})
	}
}
