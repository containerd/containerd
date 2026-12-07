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

package sandbox

import (
	"path/filepath"
	"testing"

	"github.com/containerd/errdefs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/anypb"
)

func TestWithRuntimePath(t *testing.T) {
	var opts CreateOptions
	require.NoError(t, WithRuntimePath("")(&opts))
	assert.Empty(t, opts.RuntimePath, "an empty path keeps the runtime name")

	// An absolute path of this platform (a leading slash is not absolute on
	// Windows).
	abs := filepath.Join(t.TempDir(), "containerd-shim-example-v1")
	require.NoError(t, WithRuntimePath(abs)(&opts))
	assert.Equal(t, abs, opts.RuntimePath)

	err := WithRuntimePath("containerd-shim-example-v1")(&opts)
	require.Error(t, err, "a relative path would be taken for a runtime name")
	assert.True(t, errdefs.IsInvalidArgument(err))
}

func TestPrepareRestoreRetainsIndependentDestinationConfiguration(t *testing.T) {
	config := &anypb.Any{TypeUrl: "example/container", Value: []byte("saved")}
	options := PrepareRestoreOptions{OperationID: "restore-id", CheckpointPath: "/checkpoint", Options: map[string]string{"mode": "native"},
		SandboxConfig: config, Containers: []PodRestoreContainer{{Name: "app", Config: config}}, RuntimeHandler: "kata-qemu"}
	apply := WithPrepareRestore(options)
	var first, second CreateOptions
	require.NoError(t, apply(&first))
	config.Value[0] = 'X'
	options.Options["mode"] = "changed"
	require.NoError(t, apply(&second))
	first.PrepareRestore.Options["mode"] = "first-only"
	wire := first.PrepareRestore.ToProto()
	require.Equal(t, "restore-id", wire.GetOperationID())
	require.Equal(t, "kata-qemu", wire.GetRuntimeHandler())
	require.Equal(t, "saved", string(wire.GetSandboxConfig().GetValue()))
	require.Equal(t, "saved", string(wire.GetContainers()[0].GetConfig().GetValue()))
	require.Equal(t, "changed", second.PrepareRestore.Options["mode"])
	require.Equal(t, first.PrepareRestore.OperationID, PrepareRestoreFromProto(wire).OperationID)
}

func TestPrepareRestoreRejectsAllocatedContainerIDs(t *testing.T) {
	var options CreateOptions
	err := WithPrepareRestore(PrepareRestoreOptions{OperationID: "restore-id", Containers: []PodRestoreContainer{{ID: "already-allocated", Name: "app"}}})(&options)
	require.Error(t, err)
	require.Nil(t, options.PrepareRestore)
}

func TestMissingCheckpointCapabilitiesRemainUnsupported(t *testing.T) {
	require.Equal(t, CheckpointCapabilities{}, CheckpointCapabilitiesFromProto(nil))
	require.Nil(t, (*PrepareRestoreOptions)(nil).ToProto())
	var encoded *anypb.Any
	require.Nil(t, cloneAny(encoded))
}

func TestPrepareRestoreRequiresOperationIdentity(t *testing.T) {
	var options CreateOptions
	require.Error(t, WithPrepareRestore(PrepareRestoreOptions{CheckpointPath: "/checkpoint"})(&options))
	require.Nil(t, options.PrepareRestore)
}
