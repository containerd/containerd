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

package registry

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	transfertypes "github.com/containerd/containerd/api/types/transfer"
	"github.com/containerd/typeurl/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestHostDirs checks that every host directory is searched, in order,
// directly and across a marshal/unmarshal round trip.
func TestHostDirs(t *testing.T) {
	var hits atomic.Int32
	mirror := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		rw.WriteHeader(http.StatusNotFound)
	}))
	defer mirror.Close()

	empty, root := t.TempDir(), t.TempDir()
	hostDir := filepath.Join(root, "registry.test")
	require.NoError(t, os.MkdirAll(hostDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(hostDir, "hosts.toml"), fmt.Appendf(nil, "server = %q\n", mirror.URL), 0o644))

	const ref = "registry.test/library/busybox:latest"
	dirs := []string{empty, root}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	assertMirrorHit := func(t *testing.T, r *OCIRegistry) {
		t.Helper()
		before := hits.Load()
		_, _, _ = r.Resolve(ctx) // the mirror answers 404
		assert.Greater(t, hits.Load(), before, "mirror from the second host dir was not used")
	}
	resolver := func(t *testing.T, a typeurl.Any) *transfertypes.RegistryResolver {
		t.Helper()
		var s transfertypes.OCIRegistry
		require.NoError(t, typeurl.UnmarshalTo(a, &s))
		return s.Resolver
	}

	r, err := NewOCIRegistry(ctx, ref, WithHostDirs(dirs))
	require.NoError(t, err)

	t.Run("WithHostDirs", func(t *testing.T) {
		assertMirrorHit(t, r)
	})

	t.Run("round trip", func(t *testing.T) {
		a, err := r.MarshalAny(ctx, nil)
		require.NoError(t, err)
		res := resolver(t, a)
		assert.Equal(t, dirs, res.HostDirs)
		assert.Equal(t, empty, res.HostDir)

		var u OCIRegistry
		require.NoError(t, u.UnmarshalAny(ctx, nil, a))
		assertMirrorHit(t, &u)

		b, err := u.MarshalAny(ctx, nil)
		require.NoError(t, err)
		assert.Equal(t, dirs, resolver(t, b).HostDirs)
	})

	t.Run("host_dir only", func(t *testing.T) {
		a, err := typeurl.MarshalAny(&transfertypes.OCIRegistry{
			Reference: ref,
			Resolver:  &transfertypes.RegistryResolver{HostDir: root},
		})
		require.NoError(t, err)

		var u OCIRegistry
		require.NoError(t, u.UnmarshalAny(ctx, nil, a))
		assertMirrorHit(t, &u)
	})
}
