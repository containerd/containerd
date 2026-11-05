//go:build !linux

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
	"io"
	"os"

	"github.com/containerd/containerd/v2/internal/cri/server/podoperation"
	"github.com/containerd/errdefs"
)

type podCheckpointLogSource struct {
	Name   string
	Reader io.Reader
	Size   int64
}

type podCheckpointLogsArchive struct{}
type podCheckpointLogHistory struct{}
type podRestoredLog struct{}

func stagePodCheckpointLogs(context.Context, *os.File, []podCheckpointLogSource) (*podCheckpointLogsArchive, error) {
	return nil, errdefs.ErrNotImplemented
}

func openPodCheckpointLogOutput(string) (*os.File, error) { return nil, errdefs.ErrNotImplemented }
func (a *podCheckpointLogsArchive) Publish(context.Context, *os.File) error {
	return errdefs.ErrNotImplemented
}
func (a *podCheckpointLogsArchive) Close() error           { return nil }
func (a *podCheckpointLogsArchive) RemovePublished() error { return nil }
func loadPodCheckpointLogs(context.Context, string, []string) (*podCheckpointLogHistory, error) {
	return nil, errdefs.ErrNotImplemented
}
func (h *podCheckpointLogHistory) Restore(context.Context, string, string, string) (*podRestoredLog, error) {
	return nil, errdefs.ErrNotImplemented
}
func (h *podCheckpointLogHistory) Close() error { return nil }
func (l *podRestoredLog) Remove() error         { return nil }
func (l *podRestoredLog) Close() error          { return nil }
func removePodRestoreLog(string, bool) error    { return nil }

func stagePodCheckpointOutput(context.Context, *os.File) (*os.File, error) {
	return nil, errdefs.ErrNotImplemented
}
func publishPodCheckpointOutput(*os.File, *os.File) error           { return errdefs.ErrNotImplemented }
func publishedPodCheckpointPath(string) (string, error)             { return "", errdefs.ErrNotImplemented }
func removePodCheckpointStage(*podoperation.CheckpointOutput) error { return errdefs.ErrNotImplemented }
