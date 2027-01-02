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

package opts

import (
	"context"
	"io"
	"sort"
	"testing"

	"github.com/containerd/log"
	runtimespec "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func TestOrderedMounts(t *testing.T) {
	mounts := []*runtime.Mount{
		{ContainerPath: "/a/b/c"},
		{ContainerPath: "/a/b"},
		{ContainerPath: "/a/b/c/d"},
		{ContainerPath: "/a"},
		{ContainerPath: "/b"},
		{ContainerPath: "/b/c"},
	}
	expected := []*runtime.Mount{
		{ContainerPath: "/a"},
		{ContainerPath: "/b"},
		{ContainerPath: "/a/b"},
		{ContainerPath: "/b/c"},
		{ContainerPath: "/a/b/c"},
		{ContainerPath: "/a/b/c/d"},
	}
	sort.Stable(orderedMounts(mounts))
	assert.Equal(t, expected, mounts)
}

func TestWithCapabilitiesCapPrefix(t *testing.T) {
	testSpec := func() *runtimespec.Spec {
		return &runtimespec.Spec{
			Process: &runtimespec.Process{
				Capabilities: &runtimespec.LinuxCapabilities{
					Bounding: []string{"CAP_NET_RAW", "CAP_CHOWN"},
				},
			},
		}
	}

	t.Run("drop capability with CAP_ prefix", func(t *testing.T) {
		sc := &runtime.LinuxContainerSecurityContext{
			Capabilities: &runtime.Capability{
				DropCapabilities: []string{"CAP_NET_RAW"},
			},
		}
		spec := testSpec()
		assert.NoError(t, WithCapabilities(sc, nil)(context.Background(), nil, nil, spec))
		assert.NotContains(t, spec.Process.Capabilities.Bounding, "CAP_NET_RAW")
		assert.Contains(t, spec.Process.Capabilities.Bounding, "CAP_CHOWN")
	})

	t.Run("drop capability without CAP_ prefix", func(t *testing.T) {
		sc := &runtime.LinuxContainerSecurityContext{
			Capabilities: &runtime.Capability{
				DropCapabilities: []string{"NET_RAW"},
			},
		}
		spec := testSpec()
		assert.NoError(t, WithCapabilities(sc, nil)(context.Background(), nil, nil, spec))
		assert.NotContains(t, spec.Process.Capabilities.Bounding, "CAP_NET_RAW")
		assert.Contains(t, spec.Process.Capabilities.Bounding, "CAP_CHOWN")
	})

	t.Run("add capability with CAP_ prefix", func(t *testing.T) {
		sc := &runtime.LinuxContainerSecurityContext{
			Capabilities: &runtime.Capability{
				AddCapabilities: []string{"CAP_SYS_ADMIN"},
			},
		}
		spec := testSpec()
		assert.NoError(t, WithCapabilities(sc, nil)(context.Background(), nil, nil, spec))
		assert.Contains(t, spec.Process.Capabilities.Bounding, "CAP_SYS_ADMIN")
		assert.NotContains(t, spec.Process.Capabilities.Bounding, "CAP_CAP_SYS_ADMIN")
		assert.NotContains(t, spec.Process.Capabilities.Ambient, "CAP_CAP_SYS_ADMIN")
	})
}

func TestWithCapabilitiesCapAll(t *testing.T) {
	testSpec := func() *runtimespec.Spec {
		return &runtimespec.Spec{
			Process: &runtimespec.Process{
				Capabilities: &runtimespec.LinuxCapabilities{
					Bounding: []string{"CAP_NET_RAW", "CAP_CHOWN"},
				},
			},
		}
	}
	allCaps := []string{"CAP_NET_RAW", "CAP_CHOWN", "CAP_SYS_ADMIN"}

	t.Run("drop CAP_ALL drops all capabilities", func(t *testing.T) {
		sc := &runtime.LinuxContainerSecurityContext{
			Capabilities: &runtime.Capability{
				DropCapabilities: []string{"CAP_ALL"},
			},
		}
		spec := testSpec()
		assert.NoError(t, WithCapabilities(sc, allCaps)(context.Background(), nil, nil, spec))
		assert.NotContains(t, spec.Process.Capabilities.Bounding, "CAP_NET_RAW")
		assert.NotContains(t, spec.Process.Capabilities.Bounding, "CAP_CHOWN")
	})

	t.Run("add CAP_ALL adds all capabilities", func(t *testing.T) {
		sc := &runtime.LinuxContainerSecurityContext{
			Capabilities: &runtime.Capability{
				AddCapabilities: []string{"CAP_ALL"},
			},
		}
		spec := testSpec()
		assert.NoError(t, WithCapabilities(sc, allCaps)(context.Background(), nil, nil, spec))
		assert.Contains(t, spec.Process.Capabilities.Bounding, "CAP_SYS_ADMIN")
	})
}

// warnCaptureHook records logrus entries so tests can assert on warnings.
type warnCaptureHook struct {
	entries []*logrus.Entry
}

func (h *warnCaptureHook) Levels() []logrus.Level { return logrus.AllLevels }

func (h *warnCaptureHook) Fire(e *logrus.Entry) error {
	h.entries = append(h.entries, e)
	return nil
}

func TestWithCapabilitiesUnknownWarns(t *testing.T) {
	testSpec := func() *runtimespec.Spec {
		return &runtimespec.Spec{
			Process: &runtimespec.Process{
				Capabilities: &runtimespec.LinuxCapabilities{
					Bounding: []string{"CAP_NET_RAW", "CAP_CHOWN"},
				},
			},
		}
	}
	allCaps := []string{"CAP_NET_RAW", "CAP_CHOWN"}

	capturedCtx := func() (context.Context, *warnCaptureHook) {
		hook := &warnCaptureHook{}
		logger := logrus.New()
		logger.AddHook(hook)
		logger.SetOutput(io.Discard)
		return log.WithLogger(context.Background(), logrus.NewEntry(logger)), hook
	}
	warned := func(hook *warnCaptureHook) bool {
		for _, e := range hook.entries {
			if e.Level == logrus.WarnLevel {
				return true
			}
		}
		return false
	}

	t.Run("unknown capability warns and changes nothing", func(t *testing.T) {
		ctx, hook := capturedCtx()
		sc := &runtime.LinuxContainerSecurityContext{
			Capabilities: &runtime.Capability{
				DropCapabilities: []string{"NOT_A_CAP"},
			},
		}
		spec := testSpec()
		assert.NoError(t, WithCapabilities(sc, allCaps)(ctx, nil, nil, spec))
		assert.Contains(t, spec.Process.Capabilities.Bounding, "CAP_NET_RAW")
		assert.True(t, warned(hook), "expected a warning for unknown capability NOT_A_CAP")
	})

	t.Run("known capability does not warn", func(t *testing.T) {
		ctx, hook := capturedCtx()
		sc := &runtime.LinuxContainerSecurityContext{
			Capabilities: &runtime.Capability{
				DropCapabilities: []string{"NET_RAW"},
			},
		}
		spec := testSpec()
		assert.NoError(t, WithCapabilities(sc, allCaps)(ctx, nil, nil, spec))
		assert.NotContains(t, spec.Process.Capabilities.Bounding, "CAP_NET_RAW")
		assert.False(t, warned(hook), "no warning expected for known capability")
	})

	t.Run("no known set does not warn", func(t *testing.T) {
		ctx, hook := capturedCtx()
		sc := &runtime.LinuxContainerSecurityContext{
			Capabilities: &runtime.Capability{
				DropCapabilities: []string{"NOT_A_CAP"},
			},
		}
		spec := testSpec()
		assert.NoError(t, WithCapabilities(sc, nil)(ctx, nil, nil, spec))
		assert.False(t, warned(hook), "no warning expected without a known capability set")
	})
}
