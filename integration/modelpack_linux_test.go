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

package integration

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/containerd/containerd/v2/integration/images"
	"github.com/klauspost/compress/zstd"
	modelspec "github.com/modelpack/model-spec/specs-go/v1"
	digest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestModelPackRegistry(t *testing.T) (*httptest.Server, string) {
	t.Helper()

	blobs := map[digest.Digest][]byte{}
	put := func(b []byte) digest.Digest {
		d := digest.FromBytes(b)
		blobs[d] = b
		return d
	}

	// Layer 1: raw weight with filepath + file metadata (including setuid bit to verify stripping).
	weightBytes := []byte("SAFETENSORS_RAW_WEIGHT_DATA_0123456789")
	weightDigest := put(weightBytes)
	weightMeta, err := json.Marshal(modelspec.FileMetadata{
		Name: "model.safetensors",
		Mode: 0o4640,
		Uid:  9999,
		Gid:  9999,
	})
	require.NoError(t, err)

	// Layer 2: tar+gzip config (descriptor filepath annotation must be ignored for tar layers).
	cfgJSON := []byte(`{"architectures":["Qwen3ForCausalLM"],"hidden_size":4096}`)
	var cfgTar bytes.Buffer
	tw := tar.NewWriter(&cfgTar)
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name: "config.json",
		Mode: 0o644,
		Size: int64(len(cfgJSON)),
	}))
	_, err = tw.Write(cfgJSON)
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	cfgTarDiffID := digest.FromBytes(cfgTar.Bytes())

	var cfgGz bytes.Buffer
	gw := gzip.NewWriter(&cfgGz)
	_, err = gw.Write(cfgTar.Bytes())
	require.NoError(t, err)
	require.NoError(t, gw.Close())
	cfgGzDigest := put(cfgGz.Bytes())

	// Layer 3: tar+zstd code.
	scriptBytes := []byte("#!/usr/bin/env python3\nprint('ok')\n")
	var codeTar bytes.Buffer
	tw2 := tar.NewWriter(&codeTar)
	require.NoError(t, tw2.WriteHeader(&tar.Header{
		Name: "scripts/infer.py",
		Mode: 0o755,
		Size: int64(len(scriptBytes)),
	}))
	_, err = tw2.Write(scriptBytes)
	require.NoError(t, err)
	require.NoError(t, tw2.Close())
	codeTarDiffID := digest.FromBytes(codeTar.Bytes())

	var codeZstd bytes.Buffer
	zw, err := zstd.NewWriter(&codeZstd)
	require.NoError(t, err)
	_, err = zw.Write(codeTar.Bytes())
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	codeZstdDigest := put(codeZstd.Bytes())

	// Layer 4: raw doc using org.opencontainers.image.title fallback.
	readmeBytes := []byte("# Qwen Demo ModelPack Artifact\n")
	readmeDigest := put(readmeBytes)

	modelCfg, err := json.Marshal(modelspec.Model{
		Descriptor: modelspec.ModelDescriptor{
			Name:   "qwen-demo",
			Family: "qwen",
		},
		ModelFS: modelspec.ModelFS{
			Type: "layers",
			DiffIDs: []digest.Digest{
				weightDigest,
				cfgTarDiffID,
				codeTarDiffID,
				readmeDigest,
			},
		},
		Config: modelspec.ModelConfig{
			Architecture: "transformer",
			Format:       "safetensors",
		},
	})
	require.NoError(t, err)
	modelCfgDigest := put(modelCfg)

	manifest := ocispec.Manifest{
		MediaType:    ocispec.MediaTypeImageManifest,
		ArtifactType: modelspec.ArtifactTypeModelManifest,
		Config: ocispec.Descriptor{
			MediaType: modelspec.MediaTypeModelConfig,
			Digest:    modelCfgDigest,
			Size:      int64(len(modelCfg)),
		},
		Layers: []ocispec.Descriptor{
			{
				MediaType: modelspec.MediaTypeModelWeightRaw,
				Digest:    weightDigest,
				Size:      int64(len(weightBytes)),
				Annotations: map[string]string{
					modelspec.AnnotationFilepath:     "weights/model.safetensors",
					ocispec.AnnotationTitle:          "ignored.safetensors",
					modelspec.AnnotationFileMetadata: string(weightMeta),
				},
			},
			{
				MediaType: modelspec.MediaTypeModelWeightConfigGzip,
				Digest:    cfgGzDigest,
				Size:      int64(len(cfgGz.Bytes())),
				Annotations: map[string]string{
					modelspec.AnnotationFilepath: "ignored-tar-prefix/config.json",
				},
			},
			{
				MediaType: modelspec.MediaTypeModelCodeZstd,
				Digest:    codeZstdDigest,
				Size:      int64(len(codeZstd.Bytes())),
			},
			{
				MediaType: modelspec.MediaTypeModelDocRaw,
				Digest:    readmeDigest,
				Size:      int64(len(readmeBytes)),
				Annotations: map[string]string{
					ocispec.AnnotationTitle: "README.md",
				},
			},
		},
	}
	manifestBytes, err := json.Marshal(manifest)
	require.NoError(t, err)
	manifestDigest := put(manifestBytes)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v2/":
			w.Header().Set("Docker-Distribution-Api-Version", "registry/2.0")
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/v2/models/qwen/manifests/v1" || r.URL.Path == "/v2/models/qwen/manifests/"+manifestDigest.String():
			w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
			w.Header().Set("Docker-Content-Digest", manifestDigest.String())
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(manifestBytes)))
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusOK)
				return
			}
			_, _ = w.Write(manifestBytes)
		case strings.HasPrefix(r.URL.Path, "/v2/models/qwen/blobs/"):
			d := digest.Digest(strings.TrimPrefix(r.URL.Path, "/v2/models/qwen/blobs/"))
			b, ok := blobs[d]
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Docker-Content-Digest", d.String())
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(b)))
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusOK)
				return
			}
			_, _ = w.Write(b)
		default:
			http.NotFound(w, r)
		}
	}))

	imageRef := strings.TrimPrefix(srv.URL, "http://") + "/models/qwen:v1"
	return srv, imageRef
}

func TestModelPackImageVolumeMount(t *testing.T) {
	reg, modelRef := newTestModelPackRegistry(t)
	defer reg.Close()

	containerImage := images.Get(images.Alpine)

	t.Run("mount full ModelPack artifact read-only", func(t *testing.T) {
		podCtx, cnID, err := setupRunningContainerWithImageVolume(t, "", containerImage, modelRef, "", "/model")
		require.NoError(t, err)
		defer podCtx.stop(true)

		// Verify raw weight file content.
		stdout, stderr, err := runtimeService.ExecSync(cnID, []string{"cat", "/model/weights/model.safetensors"}, 0)
		require.NoError(t, err)
		assert.Empty(t, stderr)
		assert.Equal(t, "SAFETENSORS_RAW_WEIGHT_DATA_0123456789", string(stdout))

		// Verify gzip tar layer extracted at tar header path (ignoring descriptor filepath annotation).
		stdout, stderr, err = runtimeService.ExecSync(cnID, []string{"cat", "/model/config.json"}, 0)
		require.NoError(t, err)
		assert.Empty(t, stderr)
		assert.Equal(t, `{"architectures":["Qwen3ForCausalLM"],"hidden_size":4096}`, string(stdout))

		// Verify zstd tar layer extracted cleanly.
		stdout, stderr, err = runtimeService.ExecSync(cnID, []string{"cat", "/model/scripts/infer.py"}, 0)
		require.NoError(t, err)
		assert.Empty(t, stderr)
		assert.Equal(t, "#!/usr/bin/env python3\nprint('ok')\n", string(stdout))

		// Verify raw layer using org.opencontainers.image.title fallback.
		stdout, stderr, err = runtimeService.ExecSync(cnID, []string{"cat", "/model/README.md"}, 0)
		require.NoError(t, err)
		assert.Empty(t, stderr)
		assert.Equal(t, "# Qwen Demo ModelPack Artifact\n", string(stdout))

		// Verify ignored annotations did not produce stray files.
		_, _, err = runtimeService.ExecSync(cnID, []string{"test", "!", "-e", "/model/ignored.safetensors"}, 0)
		require.NoError(t, err)
		_, _, err = runtimeService.ExecSync(cnID, []string{"test", "!", "-e", "/model/ignored-tar-prefix"}, 0)
		require.NoError(t, err)

		// Verify mount is read-only.
		_, _, err = runtimeService.ExecSync(cnID, []string{"rm", "/model/README.md"}, 0)
		require.ErrorContains(t, err, "Read-only file system")
	})

	t.Run("mount ModelPack artifact with imageSubPath", func(t *testing.T) {
		podCtx, cnID, err := setupRunningContainerWithImageVolume(t, "", containerImage, modelRef, "weights", "/weights")
		require.NoError(t, err)
		defer podCtx.stop(true)

		stdout, stderr, err := runtimeService.ExecSync(cnID, []string{"cat", "/weights/model.safetensors"}, 0)
		require.NoError(t, err)
		assert.Empty(t, stderr)
		assert.Equal(t, "SAFETENSORS_RAW_WEIGHT_DATA_0123456789", string(stdout))
	})

	t.Run("reject ModelPack artifact as container rootfs", func(t *testing.T) {
		pullImagesByCRI(t, imageService, modelRef)

		podCtx := newPodTCtx(t, runtimeService, t.Name(), "modelpack")
		defer podCtx.stop(true)

		cfg := ContainerConfig("modelpack-as-container", modelRef, WithCommand("sh"))
		_, err := podCtx.rSvc.CreateContainer(podCtx.id, cfg, podCtx.cfg)
		require.ErrorContains(t, err, "unsupported container config media type")
	})
}
