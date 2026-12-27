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

package unpack

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"testing"

	"github.com/containerd/errdefs/pkg/errgrpc"
)

// TestRedactErrorGRPCRoundTrip pins how redacted errors survive the gRPC
// error encoding used between the daemon and its clients: joining two
// parallel unpack failures must not resurrect the redacted host paths
// through the status details that errgrpc attaches for wrapped errors.
//
// errgrpc serializes only the deepest error of a chain (the first error
// without Unwrap) into details; the host paths live in the intermediate
// wrap messages, which are carried by the (redacted) status message only.
func TestRedactErrorGRPCRoundTrip(t *testing.T) {
	ctx := context.Background()
	pathErr := func(key string) error {
		return &fs.PathError{
			Op:   "open",
			Path: "/var/lib/containerd/SECRET_" + key + "/fs/etc",
			Err:  errors.New("permission denied"),
		}
	}
	layer := func(key string) error {
		return fmt.Errorf("failed to extract layer (tar sha256:%s) to overlayfs as %q: %w",
			key, key, redactError(ctx, pathErr(key)))
	}

	for name, err := range map[string]error{
		"single unpack failure": layer("aaaa"),
		// unpacker.go joins the per-layer failures of a parallel unpack
		"joined parallel unpack failures": errors.Join(layer("bbbb"), layer("cccc")),
		"wrapped joined failures":         fmt.Errorf("failed to pull and unpack image %q: %w", "docker.io/library/x:latest", errors.Join(layer("bbbb"), layer("cccc"))),
	} {
		t.Run(name, func(t *testing.T) {
			native := errgrpc.ToNative(errgrpc.ToGRPC(err))
			if strings.Contains(native.Error(), "SECRET_") {
				t.Errorf("round-trip leaked a host path: %v", native)
			}
			if !strings.Contains(native.Error(), "[redacted]") {
				t.Errorf("round-trip lost the redacted message: %v", native)
			}
		})
	}
}
