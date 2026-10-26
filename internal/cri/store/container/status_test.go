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

package container

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	assertlib "github.com/stretchr/testify/assert"
	requirelib "github.com/stretchr/testify/require"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func TestDeepCopyOfWindowsAffinityCpus(t *testing.T) {
	orig := Status{
		Resources: &runtime.ContainerResources{
			Windows: &runtime.WindowsContainerResources{
				AffinityCpus: []*runtime.WindowsCpuGroupAffinity{
					{CpuMask: 0x3, CpuGroup: 0},
					nil, // test nil handling
					{CpuMask: 0xf, CpuGroup: 1},
				},
			},
		},
	}
	cp := deepCopyOf(orig)

	// Nil entries should be skipped, not copied.
	assertlib.Equal(t, 2, len(cp.Resources.Windows.AffinityCpus))
	assertlib.Equal(t, uint64(0x3), cp.Resources.Windows.AffinityCpus[0].CpuMask)
	assertlib.Equal(t, uint64(0xf), cp.Resources.Windows.AffinityCpus[1].CpuMask)

	// Mutating the copy must not affect the original.
	cp.Resources.Windows.AffinityCpus[0].CpuMask = 0xff
	assertlib.Equal(t, uint64(0x3), orig.Resources.Windows.AffinityCpus[0].CpuMask)
}

func TestDeepCopyOfLinuxAndWindows(t *testing.T) {
	orig := Status{
		Resources: &runtime.ContainerResources{
			Linux: &runtime.LinuxContainerResources{
				CpuShares: 512,
				Unified:   map[string]string{"memory.high": "1000"},
			},
			Windows: &runtime.WindowsContainerResources{
				CpuShares: 256,
			},
		},
	}
	cp := deepCopyOf(orig)

	// Both halves must survive the copy.
	requirelib.NotNil(t, cp.Resources.Linux)
	requirelib.NotNil(t, cp.Resources.Windows)
	assertlib.Equal(t, int64(512), cp.Resources.Linux.CpuShares)
	assertlib.Equal(t, int64(256), cp.Resources.Windows.CpuShares)
	assertlib.Equal(t, map[string]string{"memory.high": "1000"}, cp.Resources.Linux.Unified)

	// Mutating the copy's Unified map must not affect the original.
	cp.Resources.Linux.Unified["memory.high"] = "2000"
	assertlib.Equal(t, "1000", orig.Resources.Linux.Unified["memory.high"])
}

func TestContainerState(t *testing.T) {
	for c, test := range map[string]struct {
		status Status
		state  runtime.ContainerState
	}{
		"unknown state": {
			status: Status{
				Unknown: true,
			},
			state: runtime.ContainerState_CONTAINER_UNKNOWN,
		},
		"unknown state because there is no timestamp set": {
			status: Status{},
			state:  runtime.ContainerState_CONTAINER_UNKNOWN,
		},
		"created state": {
			status: Status{
				CreatedAt: time.Now().UnixNano(),
			},
			state: runtime.ContainerState_CONTAINER_CREATED,
		},
		"running state": {
			status: Status{
				CreatedAt: time.Now().UnixNano(),
				StartedAt: time.Now().UnixNano(),
			},
			state: runtime.ContainerState_CONTAINER_RUNNING,
		},
		"exited state": {
			status: Status{
				CreatedAt:  time.Now().UnixNano(),
				FinishedAt: time.Now().UnixNano(),
			},
			state: runtime.ContainerState_CONTAINER_EXITED,
		},
	} {
		t.Run(c, func(t *testing.T) {
			assertlib.Equal(t, test.state, test.status.State())
		})
	}
}

func TestStatusEncodeDecode(t *testing.T) {
	s := &Status{
		Pid:                 1234,
		CreatedAt:           time.Now().UnixNano(),
		StartedAt:           time.Now().UnixNano(),
		FinishedAt:          time.Now().UnixNano(),
		ExitCode:            1,
		Reason:              "test-reason",
		Message:             "test-message",
		TaskCheckpointImage: "localhost/checkpoint:test",
		RestorePending:      true,
		Removing:            true,
		Starting:            true,
		Unknown:             true,
	}
	assert := assertlib.New(t)
	data, err := s.encode()
	assert.NoError(err)
	newS := &Status{}
	assert.NoError(newS.decode(data))
	s.Removing = false // Removing should not be encoded.
	s.Starting = false // Starting should not be encoded.
	s.Unknown = false  // Unknown should not be encoded.
	assert.Equal(s, newS)

	unsupported, err := json.Marshal(&versionedStatus{
		Version: "random-test-version",
		Status:  *s,
	})
	assert.NoError(err)
	assert.Error(newS.decode(unsupported))
}

func TestStatus(t *testing.T) {
	testID := "test-id"
	testStatus := Status{
		CreatedAt: time.Now().UnixNano(),
	}
	updateStatus := Status{
		CreatedAt: time.Now().UnixNano(),
		StartedAt: time.Now().UnixNano(),
	}
	updateErr := errors.New("update error")
	assert := assertlib.New(t)
	require := requirelib.New(t)

	tempDir := t.TempDir()
	statusFile := filepath.Join(tempDir, "status")

	t.Logf("simple store and get")
	s, err := StoreStatus(tempDir, testID, testStatus)
	assert.NoError(err)
	old := s.Get()
	assert.Equal(testStatus, old)
	_, err = os.Stat(statusFile)
	assert.NoError(err)
	loaded, err := LoadStatus(tempDir, testID)
	require.NoError(err)
	assert.Equal(testStatus, loaded)

	t.Logf("failed update should not take effect")
	err = s.Update(func(o Status) (Status, error) {
		return updateStatus, updateErr
	})
	assert.Equal(updateErr, err)
	assert.Equal(testStatus, s.Get())
	loaded, err = LoadStatus(tempDir, testID)
	require.NoError(err)
	assert.Equal(testStatus, loaded)

	t.Logf("successful update should take effect but not checkpoint")
	err = s.Update(func(o Status) (Status, error) {
		return updateStatus, nil
	})
	assert.NoError(err)
	assert.Equal(updateStatus, s.Get())
	loaded, err = LoadStatus(tempDir, testID)
	require.NoError(err)
	assert.Equal(testStatus, loaded)
	// Recover status.
	assert.NoError(s.Update(func(o Status) (Status, error) {
		return testStatus, nil
	}))

	t.Logf("failed update sync should not take effect")
	err = s.UpdateSync(func(o Status) (Status, error) {
		return updateStatus, updateErr
	})
	assert.Equal(updateErr, err)
	assert.Equal(testStatus, s.Get())
	loaded, err = LoadStatus(tempDir, testID)
	require.NoError(err)
	assert.Equal(testStatus, loaded)

	t.Logf("successful update sync should take effect and checkpoint")
	err = s.UpdateSync(func(o Status) (Status, error) {
		return updateStatus, nil
	})
	assert.NoError(err)
	assert.Equal(updateStatus, s.Get())
	loaded, err = LoadStatus(tempDir, testID)
	require.NoError(err)
	assert.Equal(updateStatus, loaded)

	t.Logf("successful update should not affect existing snapshot")
	assert.Equal(testStatus, old)

	t.Logf("delete status")
	assert.NoError(s.Delete())
	_, err = LoadStatus(tempDir, testID)
	assert.Error(err)
	_, err = os.Stat(statusFile)
	assert.True(os.IsNotExist(err))

	t.Logf("delete status should be idempotent")
	assert.NoError(s.Delete())
}
