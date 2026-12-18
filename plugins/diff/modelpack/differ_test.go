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

package modelpack

import (
	"context"
	"testing"

	"github.com/containerd/errdefs"
	modelspec "github.com/modelpack/model-spec/specs-go/v1"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"

	"github.com/containerd/containerd/v2/core/content"

	// Root is only required on Linux but the flag must be defined on every
	// platform for the root tests
	_ "github.com/containerd/containerd/v2/pkg/testutil"
)

type providerFunc func(context.Context, ocispec.Descriptor) (content.ReaderAt, error)

func (f providerFunc) ReaderAt(ctx context.Context, desc ocispec.Descriptor) (content.ReaderAt, error) {
	return f(ctx, desc)
}

func TestDifferFallThrough(t *testing.T) {
	ctx := t.Context()
	d := NewDiffer(providerFunc(func(context.Context, ocispec.Descriptor) (content.ReaderAt, error) {
		return nil, errdefs.ErrNotImplemented
	}), nil)

	// Layers of other media types and creating diffs are left to the next differ.
	_, err := d.Apply(ctx, ocispec.Descriptor{MediaType: ocispec.MediaTypeImageLayerGzip}, nil)
	assert.ErrorIs(t, err, errdefs.ErrNotImplemented)
	_, err = d.Compare(ctx, nil, nil)
	assert.ErrorIs(t, err, errdefs.ErrNotImplemented)

	// A failure on a ModelPack layer is not: no other differ can apply it.
	_, err = d.Apply(ctx, ocispec.Descriptor{MediaType: modelspec.MediaTypeModelWeight}, nil)
	assert.Error(t, err)
	assert.NotErrorIs(t, err, errdefs.ErrNotImplemented)

	// A raw layer without a safe destination is rejected before it is read.
	_, err = d.Apply(ctx, ocispec.Descriptor{
		MediaType:   modelspec.MediaTypeModelWeightRaw,
		Annotations: map[string]string{modelspec.AnnotationFilepath: "../outside.bin"},
	}, nil)
	assert.ErrorIs(t, err, errdefs.ErrInvalidArgument)
}
