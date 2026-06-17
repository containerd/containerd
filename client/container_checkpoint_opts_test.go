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

package client

import (
	"context"
	"testing"

	runcoptions "github.com/containerd/containerd/api/types/runc/options"
	"github.com/containerd/containerd/api/types/runtimeoptions/v1"
	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/plugins/content/local"
	"github.com/containerd/errdefs"
	"github.com/containerd/typeurl/v2"
	imagespec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWithCheckpointRuntimeOptionsValidation(t *testing.T) {
	tests := []struct {
		name      string
		options   any
		expectErr bool
	}{
		{
			name:      "Binary name",
			options:   &runcoptions.Options{BinaryName: "crun", SystemdCgroup: true},
			expectErr: true,
		},
		{
			name:    "Default runtime binary",
			options: &runcoptions.Options{SystemdCgroup: true},
		},
		{
			name:      "Other runtime options type",
			options:   &runtimeoptions.Options{ConfigPath: "/etc/runtime.toml"},
			expectErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runtimeOptions, err := typeurl.MarshalAny(tt.options)
			require.NoError(t, err)
			store, err := local.NewStore(t.TempDir())
			require.NoError(t, err)

			var index imagespec.Index
			err = WithCheckpointRuntime(context.Background(), &Client{services: services{contentStore: store}}, &containers.Container{
				ID:      "test-id",
				Runtime: containers.RuntimeInfo{Options: runtimeOptions},
			}, &index, nil)

			if tt.expectErr {
				assert.True(t, errdefs.IsInvalidArgument(err), "expected invalid argument, got %v", err)
				assert.Empty(t, index.Manifests)
			} else {
				require.NoError(t, err)
				require.Len(t, index.Manifests, 1)
				assert.Equal(t, images.MediaTypeContainerd1CheckpointRuntimeOptions, index.Manifests[0].MediaType)
			}
		})
	}
}
