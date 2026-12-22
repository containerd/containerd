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
	"context"
	"fmt"
	"testing"
	"time"

	containerd "github.com/containerd/containerd/v2/client"
	coreimages "github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/integration/images"
	"github.com/containerd/errdefs"
	"github.com/stretchr/testify/require"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func TestImageTagWithoutRegistryNotVisibleInCRI(t *testing.T) {
	ctx := t.Context()
	baseImage := images.Get(images.BusyBox)

	t.Logf("Pulling base image %s", baseImage)
	img, err := containerdClient.Pull(ctx, baseImage)
	require.NoError(t, err)

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	shortTag := "busybox:hidden-" + suffix
	normalizedShortTag := "docker.io/library/" + shortTag
	fullTag := "docker.io/library/busybox:visible-" + suffix

	createTag(t, ctx, img, shortTag)
	createTag(t, ctx, img, fullTag)
	waitForImageEventSync(t, fullTag)

	for _, hidden := range []string{shortTag, normalizedShortTag} {
		criImage, err := imageService.ImageStatus(&runtime.ImageSpec{Image: hidden})
		require.NoError(t, err)
		require.Nil(t, criImage, "ImageStatus(%q) should not resolve a short tag", hidden)
	}

	criImage, err := imageService.ImageStatus(&runtime.ImageSpec{Image: fullTag})
	require.NoError(t, err)
	require.NotNil(t, criImage)
	require.Contains(t, criImage.RepoTags, fullTag)
	require.NotContains(t, criImage.RepoTags, shortTag)
	require.NotContains(t, criImage.RepoTags, normalizedShortTag)

	criImages, err := imageService.ListImages(nil)
	require.NoError(t, err)
	require.True(t, containsTag(criImages, fullTag), "Canonical tag should be listed in CRI ListImages")
	require.False(t, containsTag(criImages, shortTag), "Short tag should not be listed in CRI ListImages")
	require.False(t, containsTag(criImages, normalizedShortTag), "Normalized short tag should not be listed in CRI ListImages")
}

func createTag(t *testing.T, ctx context.Context, img containerd.Image, tagName string) {
	t.Helper()

	t.Cleanup(func() {
		err := containerdClient.ImageService().Delete(context.Background(), tagName)
		if err != nil && !errdefs.IsNotFound(err) {
			require.NoError(t, err)
		}
	})

	_, err := containerdClient.ImageService().Create(ctx, coreimages.Image{
		Name:   tagName,
		Target: img.Target(),
	})
	require.NoError(t, err)
}

func waitForImageEventSync(t *testing.T, tagName string) {
	t.Helper()

	require.NoError(t, Eventually(func() (bool, error) {
		criImage, err := imageService.ImageStatus(&runtime.ImageSpec{Image: tagName})
		if err != nil || criImage == nil {
			return false, err
		}
		criImages, err := imageService.ListImages(nil)
		if err != nil {
			return false, err
		}
		return containsTag(criImages, tagName), nil
	}, 100*time.Millisecond, 10*time.Second), "Tag %q did not become visible in CRI", tagName)
}

func containsTag(images []*runtime.Image, tag string) bool {
	for _, img := range images {
		for _, t := range img.RepoTags {
			if t == tag {
				return true
			}
		}
	}
	return false
}
