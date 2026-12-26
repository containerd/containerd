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
	"sort"

	reference "github.com/distribution/reference"
	imagedigest "github.com/opencontainers/go-digest"
)

// ParseImageReferences parses a list of arbitrary image references and returns
// the repo tags and digests. It skips references that ParseAnyReference
// normalizes to a different string.
func ParseImageReferences(refs []string) (repoTags, repoDigests []string) {
	for _, ref := range refs {
		parsed, err := reference.ParseAnyReference(ref)
		if err != nil || parsed.String() != ref {
			continue
		}
		if _, ok := parsed.(reference.Canonical); ok {
			repoDigests = append(repoDigests, ref)
		} else if _, ok := parsed.(reference.Tagged); ok {
			repoTags = append(repoTags, ref)
		}
	}
	return repoTags, repoDigests
}

func SortImageReferences(refs []string) []string {
	var unchanged, unnormalized []string
	for _, ref := range refs {
		if parsed, err := reference.ParseAnyReference(ref); err == nil && parsed.String() != ref {
			unnormalized = append(unnormalized, ref)
		} else {
			unchanged = append(unchanged, ref)
		}
	}
	sort.Strings(unnormalized)
	return append(reference.Sort(unchanged), unnormalized...)
}

// GetRepoDigestAndTag returns image repoDigest and repoTag of the named image reference.
func GetRepoDigestAndTag(namedRef reference.Named, digest imagedigest.Digest) (string, string) {
	var repoTag, repoDigest string
	if _, ok := namedRef.(reference.NamedTagged); ok {
		repoTag = namedRef.String()
	}
	if _, ok := namedRef.(reference.Canonical); ok {
		repoDigest = namedRef.String()
	} else {
		repoDigest = namedRef.Name() + "@" + digest.String()
	}
	return repoDigest, repoTag
}
