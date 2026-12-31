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

package podsandbox

import (
	"context"
	"strings"
	"testing"

	"github.com/containerd/containerd/v2/internal/cri/server/podsandbox/types"
	"github.com/containerd/containerd/v2/internal/cri/store/sandbox"
	"github.com/containerd/errdefs"
	"k8s.io/cri-api/pkg/apis/runtime/v1"
)

func TestW10ControllerRejectsBeforeImageSnapshotTask(t *testing.T) {
	c := &Controller{store: NewStore()}
	c.config.RootDir = t.TempDir()
	pod := types.NewPodSandbox("session", sandbox.Status{})
	pod.Metadata = sandbox.Metadata{ID: "session", RuntimeHandler: "kata-fc-restore-canary", Config: &v1.PodSandboxConfig{Annotations: map[string]string{"io.katacontainers.experimental.restore.manifest": "sha256:" + strings.Repeat("a", 64)}}}
	if err := c.store.Save(pod); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if p := recover(); p != nil {
			t.Errorf("controller accessed uninstalled image/snapshot/task dependency before gate: %T", p)
		}
	}()
	_, err := c.Start(context.Background(), "session")
	if !errdefs.IsFailedPrecondition(err) {
		t.Errorf("expected gated rejection, got %v", err)
	}
}
