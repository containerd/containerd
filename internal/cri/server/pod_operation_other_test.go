//go:build !linux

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

package server

import (
	"testing"

	"github.com/containerd/errdefs"
	"github.com/stretchr/testify/require"
)

func TestPodOperationPlatformSupport(t *testing.T) {
	c := newTestCRIService()
	manager, err := c.lifecycleOperationManager(t.Context())
	require.NoError(t, err)
	require.Nil(t, manager)
	_, err = c.podOperationManager(t.Context())
	require.ErrorIs(t, err, errdefs.ErrNotImplemented)
}
