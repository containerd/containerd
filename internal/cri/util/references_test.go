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

package util

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/distribution/reference"
	"github.com/opencontainers/go-digest"
)

func TestParseImageReferences(t *testing.T) {
	refs := []string{
		"gcr.io/library/busybox@sha256:e6693c20186f837fc393390135d8a598a96a833917917789d63766cab6c59582",
		"gcr.io/library/busybox:1.2@sha256:e6693c20186f837fc393390135d8a598a96a833917917789d63766cab6c59582",
		"gcr.io/library/busybox:1.2",
		"docker.io/library/busybox:1.2",
		"sha256:e6693c20186f837fc393390135d8a598a96a833917917789d63766cab6c59582",
		"busybox:fixed",
		"busybox@sha256:e6693c20186f837fc393390135d8a598a96a833917917789d63766cab6c59582",
		"docker.io/busybox:1.2",
		"index.docker.io/library/busybox:1.2",
		"library/docker.io:v1",
		"busybox:docker.io",
		"arbitrary-ref",
	}
	expectedTags := []string{
		"gcr.io/library/busybox:1.2",
		"docker.io/library/busybox:1.2",
	}
	expectedDigests := []string{
		"gcr.io/library/busybox@sha256:e6693c20186f837fc393390135d8a598a96a833917917789d63766cab6c59582",
		"gcr.io/library/busybox:1.2@sha256:e6693c20186f837fc393390135d8a598a96a833917917789d63766cab6c59582",
	}
	tags, digests := ParseImageReferences(refs)
	assert.Equal(t, expectedTags, tags)
	assert.Equal(t, expectedDigests, digests)
}

func TestSortImageReferences(t *testing.T) {
	const (
		imgDigest = "sha256:e6693c20186f837fc393390135d8a598a96a833917917789d63766cab6c59582"
		imgID     = "sha256:873ed75102791e5b0b8a7fcd41606c92fcec98d56d05ead4ac5131650004c136"
	)

	for _, test := range []struct {
		desc     string
		input    []string
		expected []string
	}{
		{
			desc: "preserves specificity order when registry sorts after sha256",
			input: []string{
				imgID,
				"us-central1-docker.pkg.dev/k8s-artifacts-prod/images/pause@" + imgDigest,
				"us-central1-docker.pkg.dev/k8s-artifacts-prod/images/pause:3.10",
			},
			expected: []string{
				"us-central1-docker.pkg.dev/k8s-artifacts-prod/images/pause:3.10",
				"us-central1-docker.pkg.dev/k8s-artifacts-prod/images/pause@" + imgDigest,
				imgID,
			},
		},
		{
			desc: "keeps unnormalized names unchanged and sorts them last",
			input: []string{
				"app:dev",
				"docker.io/busybox:1.2",
				"index.docker.io/library/busybox:1.2",
				"registry.k8s.io/pause:3.7",
				"registry.k8s.io/pause@" + imgDigest,
				"registry.k8s.io/pause:3.7@" + imgDigest,
				"registry.k8s.io/pause",
				imgID,
				"Unparseable/Ref:1",
			},
			expected: []string{
				"registry.k8s.io/pause:3.7@" + imgDigest,
				"registry.k8s.io/pause:3.7",
				"registry.k8s.io/pause@" + imgDigest,
				"registry.k8s.io/pause",
				imgID,
				"Unparseable/Ref:1",
				"app:dev",
				"docker.io/busybox:1.2",
				"index.docker.io/library/busybox:1.2",
			},
		},
	} {
		t.Run(test.desc, func(t *testing.T) {
			orig := append([]string(nil), test.input...)
			got := SortImageReferences(test.input)
			assert.Equal(t, test.expected, got)
			assert.Equal(t, orig, test.input)
		})
	}
}

func TestGetRepoDigestAndTag(t *testing.T) {
	digest := digest.Digest("sha256:e6693c20186f837fc393390135d8a598a96a833917917789d63766cab6c59582")
	for _, test := range []struct {
		desc               string
		ref                string
		expectedRepoDigest string
		expectedRepoTag    string
	}{
		{
			desc:               "repo tag should be empty if original ref has no tag",
			ref:                "gcr.io/library/busybox@" + digest.String(),
			expectedRepoDigest: "gcr.io/library/busybox@" + digest.String(),
		},
		{
			desc:               "repo tag should not be empty if original ref has tag",
			ref:                "gcr.io/library/busybox:latest",
			expectedRepoDigest: "gcr.io/library/busybox@" + digest.String(),
			expectedRepoTag:    "gcr.io/library/busybox:latest",
		},
	} {
		t.Run(test.desc, func(t *testing.T) {
			named, err := reference.ParseDockerRef(test.ref)
			assert.NoError(t, err)
			repoDigest, repoTag := GetRepoDigestAndTag(named, digest)
			assert.Equal(t, test.expectedRepoDigest, repoDigest)
			assert.Equal(t, test.expectedRepoTag, repoTag)
		})
	}
}
