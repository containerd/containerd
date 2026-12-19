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

package local

import (
	"context"
	"errors"
	"testing"

	"github.com/containerd/errdefs"
	"github.com/containerd/platforms"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/containerd/containerd/v2/core/transfer"
	"github.com/containerd/containerd/v2/core/transfer/image"
	"github.com/containerd/containerd/v2/core/unpack"
	"github.com/containerd/containerd/v2/defaults"
)

// TestPullSkipMissing checks that a pull to an image store which skips the
// missing content is rejected, before anything is resolved or fetched.
func TestPullSkipMissing(t *testing.T) {
	ctx := context.Background()
	ts := NewTransferService(nil, nil, TransferConfig{})

	// Marshal the store the same way it is sent to the transfer service
	a, err := image.NewStore("registry.test/image:latest", image.WithSkipMissing).MarshalAny(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var is image.Store
	if err := is.UnmarshalAny(ctx, nil, a); err != nil {
		t.Fatal(err)
	}

	f := &testFetcher{}
	err = ts.Transfer(ctx, f, &is)
	if !errdefs.IsInvalidArgument(err) {
		t.Fatalf("expected invalid argument error, got %v", err)
	}
	if f.resolved {
		t.Fatal("image must not be resolved")
	}

	// Without the option the pull is not rejected, it gets to resolve
	err = ts.Transfer(ctx, f, image.NewStore("registry.test/image:latest"))
	if !errors.Is(err, errTestResolve) {
		t.Fatalf("expected resolve error, got %v", err)
	}
	if !f.resolved {
		t.Fatal("image must be resolved")
	}
}

var errTestResolve = errors.New("test resolve")

type testFetcher struct {
	resolved bool
}

func (f *testFetcher) Resolve(context.Context) (string, ocispec.Descriptor, error) {
	f.resolved = true
	return "", ocispec.Descriptor{}, errTestResolve
}

func (f *testFetcher) Fetcher(context.Context, string) (transfer.Fetcher, error) {
	return nil, errors.New("not implemented")
}

func TestGetSupportedPlatform(t *testing.T) {
	supportedPlatforms := []unpack.Platform{
		{
			Platform:       platforms.OnlyStrict(platforms.MustParse("linux/amd64")),
			SnapshotterKey: "native",
		},
		{
			Platform:       platforms.OnlyStrict(platforms.MustParse("linux/amd64")),
			SnapshotterKey: "devmapper",
		},
		{
			Platform:       platforms.OnlyStrict(platforms.MustParse("linux/arm64")),
			SnapshotterKey: "native",
		},
		{
			Platform:       platforms.OnlyStrict(platforms.MustParse("linux/arm")),
			SnapshotterKey: "native",
		},
		{
			Platform:       platforms.DefaultStrict(),
			SnapshotterKey: defaults.DefaultSnapshotter,
		},
	}

	for _, testCase := range []struct {
		// Name is the name of the test
		Name string

		// Input
		UnpackConfig       transfer.UnpackConfiguration
		SupportedPlatforms []unpack.Platform

		// Expected
		Match            bool
		ExpectedPlatform transfer.UnpackConfiguration
	}{
		{
			Name: "No match on input linux/arm64 and devmapper snapshotter",
			UnpackConfig: transfer.UnpackConfiguration{
				Platform:    platforms.MustParse("linux/arm64"),
				Snapshotter: "devmapper",
			},
			SupportedPlatforms: supportedPlatforms,
			Match:              false,
			ExpectedPlatform:   transfer.UnpackConfiguration{},
		},
		{
			Name: "No match on input linux/386 and native snapshotter",
			UnpackConfig: transfer.UnpackConfiguration{
				Platform:    platforms.MustParse("linux/386"),
				Snapshotter: "native",
			},
			SupportedPlatforms: supportedPlatforms,
			Match:              false,
			ExpectedPlatform:   transfer.UnpackConfiguration{},
		},
		{
			Name: "Match linux/amd64 and native snapshotter",
			UnpackConfig: transfer.UnpackConfiguration{
				Platform:    platforms.MustParse("linux/amd64"),
				Snapshotter: "native",
			},
			SupportedPlatforms: supportedPlatforms,
			Match:              true,
			ExpectedPlatform: transfer.UnpackConfiguration{
				Platform:    platforms.MustParse("linux/amd64"),
				Snapshotter: "native",
			},
		},
		{
			Name: "Match linux/arm64 and native snapshotter",
			UnpackConfig: transfer.UnpackConfiguration{
				Platform:    platforms.MustParse("linux/arm64"),
				Snapshotter: "native",
			},
			SupportedPlatforms: supportedPlatforms,
			Match:              true,
			ExpectedPlatform: transfer.UnpackConfiguration{
				Platform:    platforms.MustParse("linux/arm64"),
				Snapshotter: "native",
			},
		},
		{
			Name: "Default platform input only match with defaultSnapshotter",
			UnpackConfig: transfer.UnpackConfiguration{
				Platform: platforms.DefaultSpec(),
			},
			SupportedPlatforms: supportedPlatforms,
			Match:              true,
			ExpectedPlatform: transfer.UnpackConfiguration{
				Platform:    platforms.DefaultSpec(),
				Snapshotter: defaults.DefaultSnapshotter,
			},
		},
	} {
		t.Run(testCase.Name, func(t *testing.T) {
			m, sp := getSupportedPlatform(t.Context(), testCase.UnpackConfig, testCase.SupportedPlatforms)

			// Match result should match expected
			if m != testCase.Match {
				t.Fatalf("Expect match result %v, but got %v", testCase.Match, m)
			}

			// If match result is false, the Platform should be nil too
			if !m && sp.Platform != nil {
				t.Fatalf("Expect nil Platform when we don't have a match")
			}

			// Snapshotter should match, empty string can be compared too
			if sp.SnapshotterKey != testCase.ExpectedPlatform.Snapshotter {
				t.Fatalf("Expect SnapshotterKey %v, but got %v", testCase.ExpectedPlatform.Snapshotter, sp.SnapshotterKey)
			}

			// If the matched Platform is not nil, it should match the expected Platform
			if sp.Platform != nil && !sp.Platform.Match(testCase.ExpectedPlatform.Platform) {
				t.Fatalf("Expect Platform %v doesn't match", testCase.ExpectedPlatform.Platform)
			}
			// If the ExectedPlatform is not empty, the matched Platform should not be nil either
			if sp.Platform == nil && testCase.ExpectedPlatform.Platform.OS != "" {
				t.Fatalf("Expect Platform %v doesn't match", testCase.ExpectedPlatform.Platform)
			}
		})
	}

}

func TestGetSupportedPlatformsConfigTypes(t *testing.T) {
	const configType = "application/vnd.example.config.v1+json"
	supportedPlatforms := []unpack.Platform{
		{Platform: platforms.DefaultStrict(), SnapshotterKey: defaults.DefaultSnapshotter},
		{Platform: platforms.DefaultStrict(), SnapshotterKey: defaults.DefaultSnapshotter, ConfigType: configType},
		{Platform: platforms.DefaultStrict(), SnapshotterKey: "other"},
	}

	// Every platform of the matched snapshotter is returned in the configured
	// order, the unpacker chooses between them by config type.
	sps := getSupportedPlatforms(t.Context(), transfer.UnpackConfiguration{Platform: platforms.DefaultSpec()}, supportedPlatforms)
	if len(sps) != 2 || sps[0].ConfigType != "" || sps[1].ConfigType != configType {
		t.Fatalf("Expect the two platforms of the default snapshotter, but got %+v", sps)
	}
	for _, sp := range sps {
		if sp.SnapshotterKey != defaults.DefaultSnapshotter {
			t.Fatalf("Expect SnapshotterKey %v, but got %v", defaults.DefaultSnapshotter, sp.SnapshotterKey)
		}
	}

	sps = getSupportedPlatforms(t.Context(), transfer.UnpackConfiguration{
		Platform:    platforms.DefaultSpec(),
		Snapshotter: "missing",
	}, supportedPlatforms)
	if len(sps) != 0 {
		t.Fatalf("Expect no match, but got %+v", sps)
	}
}
