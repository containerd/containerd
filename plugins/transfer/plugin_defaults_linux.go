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

package transfer

import (
	"github.com/containerd/containerd/v2/defaults"
	"github.com/containerd/platforms"

	modelspec "github.com/modelpack/model-spec/specs-go/v1"
	specs "github.com/opencontainers/image-spec/specs-go/v1"
)

// Use EROFS snapshotter to extract EROFS native images
func erofsPlatformSpec() specs.Platform {
	p := platforms.DefaultSpec()
	p.OSFeatures = []string{"erofs"}
	return p
}

func defaultUnpackConfig() []unpackConfiguration {
	return []unpackConfiguration{
		{
			Platform:    platforms.Format(platforms.DefaultSpec()),
			Snapshotter: defaults.DefaultSnapshotter,
			Differ:      defaults.DefaultDiffer,
		},

		// Use the ModelPack differ to extract CNCF ModelPack artifacts
		{
			Platform:    platforms.Format(platforms.DefaultSpec()),
			Snapshotter: defaults.DefaultSnapshotter,
			Differ:      "modelpack",
			ConfigType:  modelspec.MediaTypeModelConfig,
			Optional:    true,
		},

		{
			Platform:    platforms.FormatAll(erofsPlatformSpec()),
			Snapshotter: "erofs",
			Differ:      "erofs",
			Optional:    true,
		},
	}
}
