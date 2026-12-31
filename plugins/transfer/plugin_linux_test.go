//go:build linux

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
	"testing"

	"github.com/containerd/containerd/v2/core/snapshots"
	"github.com/containerd/containerd/v2/core/transfer/local"
	"github.com/containerd/containerd/v2/defaults"
	"github.com/containerd/platforms"
	"github.com/containerd/plugin"
)

func TestConfigureUnpackPlatformsDefaultConfigSkipsUnavailableErofsDiffer(t *testing.T) {
	defaultSpec := platforms.DefaultSpec()
	erofsSpec := defaultSpec
	erofsSpec.OSFeatures = []string{"erofs"}

	ms, ic := newTestInitContext(t, map[string]snapshots.Snapshotter{
		defaults.DefaultSnapshotter: &testSnapshotter{},
		"erofs":                     &testSnapshotter{},
	}, []*plugin.Registration{
		newTestDiffPlugin(defaults.DefaultDiffer, testApplier{}, nil, defaultSpec),
		newTestDiffPlugin("erofs", nil, plugin.ErrSkipPlugin, erofsSpec),
	})
	lc := &local.TransferConfig{}

	err := configureUnpackPlatforms(ic, ms, defaultConfig(), lc)
	if err != nil {
		t.Fatal(err)
	}
	if len(lc.UnpackPlatforms) != 2 {
		t.Fatalf("expected default unpack platform and erofs fallback, got %d", len(lc.UnpackPlatforms))
	}
	if lc.UnpackPlatforms[0].SnapshotterKey != defaults.DefaultSnapshotter {
		t.Fatalf("expected default snapshotter, got %q", lc.UnpackPlatforms[0].SnapshotterKey)
	}
	if lc.UnpackPlatforms[0].Platform.Match(erofsSpec) {
		t.Fatal("expected default unpack platform not to match erofs platform")
	}
	// Without the EROFS differ, EROFS native images are unpacked with the
	// default snapshotter and differ.
	if lc.UnpackPlatforms[1].SnapshotterKey != defaults.DefaultSnapshotter {
		t.Fatalf("expected default snapshotter for erofs fallback, got %q", lc.UnpackPlatforms[1].SnapshotterKey)
	}
	if !lc.UnpackPlatforms[1].Platform.Match(erofsSpec) {
		t.Fatal("expected erofs fallback to match erofs platform")
	}
}

func TestConfigureUnpackPlatformsDefaultConfigPrefersErofsDiffer(t *testing.T) {
	defaultSpec := platforms.DefaultSpec()
	erofsSpec := defaultSpec
	erofsSpec.OSFeatures = []string{"erofs"}

	ms, ic := newTestInitContext(t, map[string]snapshots.Snapshotter{
		defaults.DefaultSnapshotter: &testSnapshotter{},
		"erofs":                     &testSnapshotter{},
	}, []*plugin.Registration{
		newTestDiffPlugin(defaults.DefaultDiffer, testApplier{}, nil, defaultSpec),
		newTestDiffPlugin("erofs", testApplier{}, nil, erofsSpec),
	})
	lc := &local.TransferConfig{}

	err := configureUnpackPlatforms(ic, ms, defaultConfig(), lc)
	if err != nil {
		t.Fatal(err)
	}
	if len(lc.UnpackPlatforms) != 2 {
		t.Fatalf("expected default and erofs unpack platforms without fallback, got %d", len(lc.UnpackPlatforms))
	}
	if lc.UnpackPlatforms[0].SnapshotterKey != defaults.DefaultSnapshotter {
		t.Fatalf("expected default snapshotter, got %q", lc.UnpackPlatforms[0].SnapshotterKey)
	}
	if lc.UnpackPlatforms[1].SnapshotterKey != "erofs" {
		t.Fatalf("expected erofs snapshotter, got %q", lc.UnpackPlatforms[1].SnapshotterKey)
	}
}
