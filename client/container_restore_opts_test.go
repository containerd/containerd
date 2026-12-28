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
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/pkg/protobuf/proto"
	"github.com/containerd/containerd/v2/plugins/content/local"
	"github.com/containerd/typeurl/v2"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/opencontainers/runtime-spec/specs-go"
	"github.com/stretchr/testify/require"
)

func TestRestoreLiveSpecSeparatesKataHostCgroup(t *testing.T) {
	for _, tc := range []struct {
		runtime string
		want    string
	}{
		{"io.containerd.kata.v2", "/target-ns/new-target"},
		{"io.containerd.kata-fc.v2", "/target-ns/new-target"},
		{"io.containerd.runc.v2", "/source-ns/source-task"},
	} {
		t.Run(tc.runtime, func(t *testing.T) {
			ctx := namespaces.WithNamespace(context.Background(), "target-ns")
			store, err := local.NewStore(t.TempDir())
			require.NoError(t, err)
			saved := &specs.Spec{
				Linux:       &specs.Linux{CgroupsPath: "/source-ns/source-task"},
				Annotations: map[string]string{"saved-annotation": "preserved"},
			}
			any, err := typeurl.MarshalAny(saved)
			require.NoError(t, err)
			raw, err := proto.Marshal(typeurl.MarshalProto(any))
			require.NoError(t, err)
			desc := v1.Descriptor{MediaType: images.MediaTypeContainerd1CheckpointConfig, Digest: digest.FromBytes(raw), Size: int64(len(raw))}
			require.NoError(t, content.WriteBlob(ctx, store, "saved-config", bytes.NewReader(raw), desc))
			client, err := New("", WithServices(WithContentStore(store)))
			require.NoError(t, err)
			defer client.Close()
			index := &v1.Index{Manifests: []v1.Descriptor{desc}, Annotations: map[string]string{checkpointRuntimeNameLabel: tc.runtime}}
			c := &containers.Container{ID: "new-target"}
			require.NoError(t, WithRestoreLiveSpec(ctx, "new-target", client, nil, index)(ctx, client, c))
			var restored specs.Spec
			require.NoError(t, json.Unmarshal(c.Spec.GetValue(), &restored))
			require.Equal(t, tc.want, restored.Linux.CgroupsPath)
			require.Equal(t, "true", restored.Annotations[restoreIntentAnnotation])
			require.Equal(t, "preserved", restored.Annotations["saved-annotation"])
		})
	}
}
