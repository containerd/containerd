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
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/core/metadata"
	sandboxapi "github.com/containerd/containerd/v2/core/sandbox"
	"github.com/containerd/containerd/v2/internal/cri/restoreintent"
	"github.com/containerd/containerd/v2/internal/cri/store/image"
	"github.com/containerd/containerd/v2/internal/cri/store/label"
	sandboxstore "github.com/containerd/containerd/v2/internal/cri/store/sandbox"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/pkg/os"
	"github.com/containerd/containerd/v2/plugins/content/local"
	"github.com/containerd/errdefs"
	"github.com/opencontainers/go-digest"
	imagespec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
	"go.etcd.io/bbolt"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// A matching echo must reach the controller without changing the stored intent;
// an echo cannot introduce or replace it. Only the external controller is fake.
func TestCreateContainerRestoreSandboxEcho(t *testing.T) {
	const annotation = "io.katacontainers.experimental.restore.manifest"
	digest := "sha256:" + strings.Repeat("a", 64)
	other := "sha256:" + strings.Repeat("b", 64)
	for _, tc := range []struct {
		name      string
		stored    map[string]string
		echo      map[string]string
		workload  map[string]string
		handler   string
		wantError func(error) bool
	}{
		{"matching", map[string]string{annotation: digest}, map[string]string{annotation: digest}, nil, "kata-fc-restore-canary", errdefs.IsNotImplemented},
		{"omitted", map[string]string{annotation: digest}, nil, nil, "kata-fc-restore-canary", errdefs.IsNotImplemented},
		{"mismatch", map[string]string{annotation: digest}, map[string]string{annotation: other}, nil, "kata-fc-restore-canary", errdefs.IsFailedPrecondition},
		{"empty", map[string]string{annotation: digest}, map[string]string{annotation: ""}, nil, "kata-fc-restore-canary", errdefs.IsFailedPrecondition},
		{"cold-opt-in", nil, map[string]string{annotation: digest}, nil, "kata-fc", errdefs.IsFailedPrecondition},
		{"wrong-handler", map[string]string{annotation: digest}, map[string]string{annotation: digest}, nil, "kata-fc", errdefs.IsInvalidArgument},
		{"malformed-stored", map[string]string{annotation: "invalid"}, nil, nil, "kata-fc-restore-canary", errdefs.IsInvalidArgument},
		{"workload-opt-in", map[string]string{annotation: digest}, nil, map[string]string{annotation: digest}, "kata-fc-restore-canary", errdefs.IsInvalidArgument},
		{"reserved-marker", map[string]string{annotation: digest}, nil, map[string]string{restoreintent.RuntimeAnnotation: "true"}, "kata-fc-restore-canary", errdefs.IsInvalidArgument},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &runtime.PodSandboxConfig{
				Metadata:    &runtime.PodSandboxMetadata{Uid: "target-uid", Namespace: "test", Name: "target"},
				Annotations: tc.stored,
			}
			stored := sandboxstore.NewSandbox(sandboxstore.Metadata{ID: "target-sandbox", Config: cfg, RuntimeHandler: tc.handler}, sandboxstore.Status{})
			c := &criService{
				sandboxStore:   sandboxstore.NewStore(label.NewStore(), nil),
				sandboxService: &fakeSandboxService{},
			}
			if err := c.sandboxStore.Add(stored); err != nil {
				t.Fatal(err)
			}
			req := &runtime.CreateContainerRequest{
				PodSandboxId: stored.ID,
				Config: &runtime.ContainerConfig{
					Metadata:    &runtime.ContainerMetadata{Name: "workload"},
					Image:       &runtime.ImageSpec{Image: "checkpoint.example/template:v1"},
					Annotations: tc.workload,
				},
				SandboxConfig: &runtime.PodSandboxConfig{Metadata: cfg.Metadata, Annotations: tc.echo},
			}
			want, present := tc.stored[annotation]
			_, err := c.CreateContainer(context.Background(), req)
			if !tc.wantError(err) {
				t.Fatalf("unexpected error class: %v", err)
			}
			after, err := c.sandboxStore.Get(stored.ID)
			if err != nil {
				t.Fatal(err)
			}
			got, exists := after.Config.Annotations[annotation]
			if got != want || exists != present {
				t.Fatalf("stored intent changed: %q, present=%t; want %q, present=%t", got, exists, want, present)
			}
		})
	}
}

type restoreContractSandboxService struct{ fakeSandboxService }

func (*restoreContractSandboxService) SandboxStatus(_ context.Context, _, id string, _ bool) (sandboxapi.ControllerStatus, error) {
	return sandboxapi.ControllerStatus{SandboxID: id}, nil
}

type restoreContractImageService struct{ fakeImageService }

func (*restoreContractImageService) LocalResolve(string) (image.Image, error) {
	return image.Image{}, errdefs.ErrPermissionDenied
}

// Removing the restore-only guard must expose the ordinary LocalResolve error.
// OCI detection, session binding/rollback and name reservation are real; only
// the external sandbox controller and final image-resolution boundary are fake.
func TestCreateContainerRestoreRejectsOrdinaryImage(t *testing.T) {
	// Keep these image names distinct from files when checking for checkpoint archives.
	t.Chdir(t.TempDir())
	for _, tc := range []struct {
		name, image   string
		restore, echo bool
		want          error
	}{
		{"ordinary-with-echo", "ordinary", true, true, errdefs.ErrFailedPrecondition},
		{"ordinary-without-echo", "ordinary", true, false, errdefs.ErrFailedPrecondition},
		{"missing-image", "missing", true, false, errdefs.ErrFailedPrecondition},
		{"detection-error", "missing-blob", true, false, errdefs.ErrNotFound},
		{"cold-ordinary", "ordinary", false, false, errdefs.ErrPermissionDenied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := namespaces.WithNamespace(context.Background(), "k8s.io")
			root := t.TempDir()
			cs, err := local.NewStore(filepath.Join(root, "content"))
			require.NoError(t, err)
			const metadataDBFileMode = 0o600
			db, err := bbolt.Open(filepath.Join(root, "metadata.db"), metadataDBFileMode, nil)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			m := metadata.NewDB(db, cs, nil)
			require.NoError(t, m.Init(ctx))
			imageStore := metadata.NewImageStore(m)
			writeBlob := func(raw []byte, mediaType string) imagespec.Descriptor {
				desc := imagespec.Descriptor{MediaType: mediaType, Digest: digest.FromBytes(raw), Size: int64(len(raw))}
				require.NoError(t, content.WriteBlob(ctx, cs, desc.Digest.Encoded(), bytes.NewReader(raw), desc))
				return desc
			}
			config := writeBlob([]byte(`{"architecture":"amd64","os":"linux","rootfs":{"type":"layers","diff_ids":[]}}`), imagespec.MediaTypeImageConfig)
			manifest := imagespec.Manifest{MediaType: imagespec.MediaTypeImageManifest, Config: config, Layers: []imagespec.Descriptor{}}
			manifest.SchemaVersion = 2
			raw, err := json.Marshal(manifest)
			require.NoError(t, err)
			ordinary := writeBlob(raw, imagespec.MediaTypeImageManifest)
			_, err = imageStore.Create(ctx, images.Image{Name: "ordinary", Target: ordinary})
			require.NoError(t, err)
			_, err = imageStore.Create(ctx, images.Image{Name: "missing-blob", Target: imagespec.Descriptor{
				MediaType: imagespec.MediaTypeImageIndex, Digest: digest.FromString("absent-index"), Size: 123,
			}})
			require.NoError(t, err)
			client, err := client.New("", client.WithServices(client.WithImageStore(imageStore), client.WithContentStore(cs)))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, client.Close()) })
			c := newTestCRIService()
			c.client = client
			c.sandboxService = &restoreContractSandboxService{}
			c.ImageService = &restoreContractImageService{}
			c.config.RootDir = filepath.Join(root, "root")
			c.config.StateDir = filepath.Join(root, "state")
			c.os = os.RealOS{}
			cfg := &runtime.PodSandboxConfig{Metadata: &runtime.PodSandboxMetadata{Uid: "target-uid", Namespace: "test", Name: "target"}}
			stored := sandboxstore.NewSandbox(sandboxstore.Metadata{ID: "target-sandbox", Config: cfg, RuntimeHandler: "kata-fc"}, sandboxstore.Status{})
			policy := restoreintent.TargetPolicy{Namespace: "k8s.io", PodUID: "target-uid", SandboxID: stored.ID, Digest: "sha256:" + strings.Repeat("a", 64)}
			if tc.restore {
				stored.RuntimeHandler = "kata-fc-restore-canary"
				cfg.Annotations = map[string]string{restoreintent.ManifestAnnotation: policy.Digest}
				_, err := metadata.NewSandboxStore(m).Create(ctx, sandboxapi.Sandbox{ID: stored.ID, Runtime: sandboxapi.RuntimeOpts{Name: "io.test"}})
				require.NoError(t, err)
				c.restoreSessions = &restoreintent.Sessions{DB: m}
				// Private unit fixture: prepared coordination intent only. No manifest,
				// verified profile, VM or device ownership is created or claimed.
				prepared, err := json.Marshal(restoreintent.Prepared{Version: 1, Policy: policy})
				require.NoError(t, err)
				require.NoError(t, m.Update(func(tx *bbolt.Tx) error {
					bucket, err := tx.CreateBucketIfNotExists([]byte("cri-vm-restore-sessions-v1"))
					if err != nil {
						return err
					}
					return bucket.Put([]byte(stored.ID), prepared)
				}))
			}
			require.NoError(t, c.sandboxStore.Add(stored))
			req := &runtime.CreateContainerRequest{
				PodSandboxId:  stored.ID,
				Config:        &runtime.ContainerConfig{Metadata: &runtime.ContainerMetadata{Name: "workload"}, Image: &runtime.ImageSpec{Image: tc.image}},
				SandboxConfig: &runtime.PodSandboxConfig{Metadata: cfg.Metadata},
			}
			if tc.echo {
				req.SandboxConfig.Annotations = map[string]string{restoreintent.ManifestAnnotation: policy.Digest}
			}
			response, err := c.CreateContainer(ctx, req)
			require.Nil(t, response)
			require.True(t, errors.Is(err, tc.want), "expected %v, got %v", tc.want, err)
			if tc.name == "detection-error" {
				require.Contains(t, err.Error(), "failed to read image blob")
			}
			if !tc.restore {
				require.Contains(t, err.Error(), "failed to resolve image")
			}
			name := makeContainerName(req.Config.Metadata, cfg.Metadata)
			require.NoError(t, c.containerNameIndex.Reserve(name, "next-attempt"), "failed requests must release the name")
			if tc.restore {
				require.NoError(t, m.View(func(tx *bbolt.Tx) error {
					var after restoreintent.Prepared
					if err := json.Unmarshal(tx.Bucket([]byte("cri-vm-restore-sessions-v1")).Get([]byte(stored.ID)), &after); err != nil {
						return err
					}
					require.Empty(t, after.WorkloadID, "failed requests must unbind the generated workload identity")
					return nil
				}))
			}
		})
	}
}
