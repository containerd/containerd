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
	"strings"
	"testing"

	"github.com/containerd/containerd/v2/internal/cri/restoreintent"
	"github.com/containerd/containerd/v2/internal/cri/store/label"
	"github.com/containerd/containerd/v2/internal/cri/store/sandbox"
	"github.com/containerd/containerd/v2/internal/registrar"
	"github.com/containerd/errdefs"
	"github.com/containerd/errdefs/pkg/errgrpc"
	"github.com/containerd/log"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/cri-api/pkg/apis/runtime/v1"
)

// With no side-effecting dependencies installed, reaching any such dependency
// fails the test. Recovery converts pre-gate baseline panics into an assertion.
func w10Call(t *testing.T, call func() error) error {
	t.Helper()
	defer func() {
		if p := recover(); p != nil {
			t.Errorf("restore reached an uninstalled dependency before rejection: %T", p)
		}
	}()
	return call()
}

func TestW10RunPodSandboxRejectsBeforeDependencies(t *testing.T) {
	for _, tc := range []struct {
		name, value, handler string
	}{
		{"wrong-handler", "sha256:" + strings.Repeat("a", 64), "kata-fc"},
		{"empty", "", "kata-fc-restore-canary"},
		{"path", "/private/secret-manifest", "kata-fc-restore-canary"},
		{"uppercase", "sha256:" + strings.Repeat("A", 64), "kata-fc-restore-canary"},
		{"short", "sha256:abc", "kata-fc-restore-canary"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &criService{}
			req := &v1.RunPodSandboxRequest{RuntimeHandler: tc.handler, Config: &v1.PodSandboxConfig{Metadata: &v1.PodSandboxMetadata{Uid: "pod-uid", Namespace: "ns", Name: "pod", Attempt: 2}, Annotations: map[string]string{"io.katacontainers.experimental.restore.manifest": tc.value}}}
			var logs bytes.Buffer
			logger := logrus.New()
			logger.SetLevel(logrus.DebugLevel)
			logger.SetOutput(&logs)
			ctx := log.WithLogger(context.Background(), logrus.NewEntry(logger))
			err := w10Call(t, func() error { _, err := c.RunPodSandbox(ctx, req); return err })
			if logs.Len() != 0 {
				t.Error("restore request was logged before rejection")
			}
			if !errdefs.IsInvalidArgument(err) {
				t.Errorf("expected InvalidArgument, got %v", err)
			}
			if err != nil && tc.value != "" && strings.Contains(err.Error(), tc.value) {
				t.Error("error leaked annotation")
			}
		})
	}
}

func TestW10ValidIntentFailsClosedBeforeDependencies(t *testing.T) {
	c := &criService{}
	req := &v1.RunPodSandboxRequest{
		RuntimeHandler: "kata-fc-restore-canary",
		Config: &v1.PodSandboxConfig{
			Metadata: &v1.PodSandboxMetadata{Uid: "pod-uid", Namespace: "ns", Name: "pod"},
			Annotations: map[string]string{
				"io.katacontainers.experimental.restore.manifest": "sha256:" + strings.Repeat("a", 64),
			},
		},
	}
	var logs bytes.Buffer
	logger := logrus.New()
	logger.SetLevel(logrus.DebugLevel)
	logger.SetOutput(&logs)
	ctx := log.WithLogger(context.Background(), logrus.NewEntry(logger))
	err := w10Call(t, func() error { _, err := c.RunPodSandbox(ctx, req); return err })
	if !errdefs.IsFailedPrecondition(err) {
		t.Fatalf("expected unresolved valid intent to fail closed, got %v", err)
	}
	if logs.Len() != 0 {
		t.Error("unresolved restore intent was logged before rejection")
	}
}

func TestW10MissingConfigGRPCClassification(t *testing.T) {
	for _, req := range []*v1.RunPodSandboxRequest{nil, {}} {
		_, err := (&criService{}).RunPodSandbox(context.Background(), req)
		if got := status.Code(errgrpc.ToGRPC(err)); got != codes.InvalidArgument {
			t.Errorf("missing config gRPC code = %v, want InvalidArgument", got)
		}
	}
}

func TestW10OrdinaryAndMissingConfig(t *testing.T) {
	for _, req := range []*v1.RunPodSandboxRequest{nil, {}, {Config: &v1.PodSandboxConfig{}}} {
		err := w10Call(t, func() error { _, err := (&criService{}).RunPodSandbox(context.Background(), req); return err })
		if err == nil || errdefs.IsFailedPrecondition(err) {
			t.Errorf("expected ordinary config validation, got %v", err)
		}
	}
	// An existing name reservation stops the ordinary path without a live client.
	// Assert its real error rather than treating any panic as ordinary progress.
	metadata := &v1.PodSandboxMetadata{Name: "cold", Namespace: "ns", Uid: "uid"}
	c := &criService{sandboxNameIndex: registrar.NewRegistrar()}
	if err := c.sandboxNameIndex.Reserve(makeSandboxName(metadata), "existing"); err != nil {
		t.Fatal(err)
	}
	err := w10Call(t, func() error {
		_, err := c.RunPodSandbox(context.Background(), &v1.RunPodSandboxRequest{Config: &v1.PodSandboxConfig{Metadata: metadata}})
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "failed to reserve sandbox name") {
		t.Fatalf("ordinary sandbox did not reach original reservation path: %v", err)
	}
}

func TestW10CreateRequestIntent(t *testing.T) {
	for _, workload := range []bool{false, true} {
		c := &criService{}
		req := &v1.CreateContainerRequest{Config: &v1.ContainerConfig{}, SandboxConfig: &v1.PodSandboxConfig{}}
		ann := map[string]string{"io.katacontainers.experimental.restore.manifest": "sha256:" + strings.Repeat("a", 64)}
		if workload {
			req.Config.Annotations = ann
		} else {
			req.SandboxConfig.Annotations = ann
			c.sandboxStore = sandbox.NewStore(label.NewStore(), nil)
			sb := sandbox.NewSandbox(sandbox.Metadata{ID: "cold", Config: &v1.PodSandboxConfig{}, RuntimeHandler: "kata-fc"}, sandbox.Status{})
			if err := c.sandboxStore.Add(sb); err != nil {
				t.Fatal(err)
			}
			req.PodSandboxId = sb.ID
		}
		_, err := c.CreateContainer(context.Background(), req)
		if workload && !errdefs.IsInvalidArgument(err) {
			t.Errorf("expected workload annotation rejected, got %v", err)
		}
		if !workload && !errdefs.IsFailedPrecondition(err) {
			t.Errorf("expected unstored sandbox intent rejected, got %v", err)
		}
	}
}

func TestW10CreateContainerRejectsStoredIntentBeforeDependencies(t *testing.T) {
	c := &criService{sandboxStore: sandbox.NewStore(label.NewStore(), nil)}
	cfg := &v1.PodSandboxConfig{Metadata: &v1.PodSandboxMetadata{Uid: "pod-uid", Namespace: "ns", Name: "pod"}, Annotations: map[string]string{"io.katacontainers.experimental.restore.manifest": "sha256:" + strings.Repeat("a", 64)}}
	sb := sandbox.NewSandbox(sandbox.Metadata{ID: "session", Config: cfg, RuntimeHandler: "kata-fc-restore-canary"}, sandbox.Status{})
	if err := c.sandboxStore.Add(sb); err != nil {
		t.Fatal(err)
	}
	req := &v1.CreateContainerRequest{PodSandboxId: "session", Config: &v1.ContainerConfig{Metadata: &v1.ContainerMetadata{Name: "workload"}}, SandboxConfig: &v1.PodSandboxConfig{Metadata: cfg.Metadata}}
	err := w10Call(t, func() error { _, err := c.CreateContainer(context.Background(), req); return err })
	if err == nil || errdefs.IsInvalidArgument(err) {
		t.Errorf("stored intent did not reach the restore workload checks: %v", err)
	}
}

// The restore phase annotation steers the shim's StartShim routing: without it
// a trusted phase-two workload would be dispatched standalone like the legacy
// direct-CRI restore. It is as reserved as RuntimeAnnotation: requests cannot
// set it, and checkpoint imports strip it alongside the reserved marker.
func TestW10PhaseAnnotationIsReserved(t *testing.T) {
	// a CreateContainer request carrying the phase annotation is rejected
	c := &criService{}
	req := &v1.CreateContainerRequest{Config: &v1.ContainerConfig{Annotations: map[string]string{
		restoreintent.PhaseAnnotation: "workload",
	}}, SandboxConfig: &v1.PodSandboxConfig{}}
	_, err := c.CreateContainer(context.Background(), req)
	if !errdefs.IsInvalidArgument(err) {
		t.Errorf("expected phase annotation on request rejected as invalid, got %v", err)
	}
}
