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
	"path/filepath"
	"testing"

	runcoptions "github.com/containerd/containerd/api/types/runc/options"
	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/pkg/protobuf/proto"
	ptypes "github.com/containerd/containerd/v2/pkg/protobuf/types"
	"github.com/containerd/errdefs"
	"github.com/opencontainers/go-digest"
	imagespec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWithRestoreRuntimeValidation(t *testing.T) {
	absRuntimePath, err := filepath.Abs("my-custom-shim")
	require.NoError(t, err)

	tests := []struct {
		name        string
		runtimePath string
		expectErr   bool
	}{
		{
			name:        "Registered runtime name",
			runtimePath: "io.containerd.runc.v2",
			expectErr:   false,
		},
		{
			name:        "Absolute path runtime",
			runtimePath: absRuntimePath,
			expectErr:   true,
		},
		{
			name:        "Relative path runtime",
			runtimePath: "shims/io.containerd.runc.v2",
			expectErr:   true,
		},
		{
			name:        "Backslash path runtime",
			runtimePath: `shims\io.containerd.runc.v2`,
			expectErr:   true,
		},
		{
			name:        "Empty runtime",
			runtimePath: "",
			expectErr:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			index := &imagespec.Index{
				Annotations: map[string]string{
					checkpointRuntimeNameLabel: tt.runtimePath,
				},
			}

			opts := WithRestoreRuntime(ctx, "test-id", nil, nil, index)

			var c containers.Container
			err := opts(ctx, nil, &c)

			if tt.expectErr {
				assert.True(t, errdefs.IsInvalidArgument(err), "expected invalid argument, got %v", err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.runtimePath, c.Runtime.Name)
			}
		})
	}
}

func TestWithRestoreRuntimeOptionsValidation(t *testing.T) {
	tests := []struct {
		name       string
		typeURL    string
		binaryName string
		expectErr  bool
	}{
		{
			name:       "Binary name",
			typeURL:    "containerd.runc.v1.Options",
			binaryName: "crun",
			expectErr:  true,
		},
		{
			name:       "Binary path",
			typeURL:    "types.containerd.io/containerd.runc.v1.Options",
			binaryName: "/usr/bin/crun",
			expectErr:  true,
		},
		{
			name:    "Default runtime binary",
			typeURL: "types.containerd.io/containerd.runc.v1.Options",
		},
		{
			name:       "Other runtime options type",
			typeURL:    "types.containerd.io/example.v1.Options",
			binaryName: "crun",
			expectErr:  true,
		},
		{
			name:    "Other runtime options type with no settings",
			typeURL: "types.containerd.io/example.v1.Options",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			data, err := proto.Marshal(&runcoptions.Options{BinaryName: tt.binaryName})
			require.NoError(t, err)
			any, err := proto.Marshal(&ptypes.Any{TypeUrl: tt.typeURL, Value: data})
			require.NoError(t, err)

			index := &imagespec.Index{
				Annotations: map[string]string{
					checkpointRuntimeNameLabel: "io.containerd.runc.v2",
				},
				Manifests: []imagespec.Descriptor{{
					MediaType: images.MediaTypeContainerd1CheckpointRuntimeOptions,
					Digest:    digest.FromBytes(any),
					Size:      int64(len(any)),
					Data:      any,
				}},
			}

			opts := WithRestoreRuntime(ctx, "test-id", nil, nil, index)

			var c containers.Container
			err = opts(ctx, &Client{}, &c)

			if tt.expectErr {
				assert.True(t, errdefs.IsInvalidArgument(err), "expected invalid argument, got %v", err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, "io.containerd.runc.v2", c.Runtime.Name)
			}
		})
	}
}
