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

package diff

import (
	"context"
	"testing"

	diffapi "github.com/containerd/containerd/api/services/diff/v1"
	"github.com/containerd/containerd/api/types"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"

	"github.com/containerd/containerd/v2/core/diff"
	"github.com/containerd/containerd/v2/core/mount"
)

var _ interface{ SyncFsEnabled() bool } = (*local)(nil)

type syncFsRecorder struct {
	applied diff.ApplyConfig
}

func (r *syncFsRecorder) Apply(ctx context.Context, desc ocispec.Descriptor, _ []mount.Mount, opts ...diff.ApplyOpt) (ocispec.Descriptor, error) {
	for _, opt := range opts {
		if err := opt(ctx, desc, &r.applied); err != nil {
			return ocispec.Descriptor{}, err
		}
	}
	return desc, nil
}

func (r *syncFsRecorder) Compare(context.Context, []mount.Mount, []mount.Mount, ...diff.Opt) (ocispec.Descriptor, error) {
	return ocispec.Descriptor{}, nil
}

func TestLocalApplySyncFs(t *testing.T) {
	for _, tc := range []struct {
		name    string
		config  bool
		request bool
		want    bool
	}{
		{"neither", false, false, false},
		{"request only", false, true, true},
		{"config only", true, false, true},
		{"both", true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := &syncFsRecorder{}
			l := &local{differs: []differ{rec}, syncfs: tc.config}

			_, err := l.Apply(t.Context(), &diffapi.ApplyRequest{
				Diff:   &types.Descriptor{MediaType: ocispec.MediaTypeImageLayer},
				SyncFs: tc.request,
			})
			require.NoError(t, err)
			require.Equal(t, tc.want, rec.applied.SyncFs)
		})
	}
}
