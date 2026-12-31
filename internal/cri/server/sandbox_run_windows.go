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
	"errors"
	"fmt"

	"github.com/containerd/errdefs"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/containerd/containerd/v2/internal/cri/annotations"
	"github.com/containerd/containerd/v2/pkg/netns"
)

func (c *criService) bringUpLoopback(string) error {
	return nil
}

func windowsSkipPauseContainerRequested(podAnnotations map[string]string) (bool, error) {
	value, present := podAnnotations[annotations.WindowsSkipPauseContainer]
	if !present || value == "false" {
		return false, nil
	}
	if value == "true" {
		return true, nil
	}
	return false, fmt.Errorf("invalid %s annotation %q: expected true or false: %w", annotations.WindowsSkipPauseContainer, value, errdefs.ErrInvalidArgument)
}

// A real pause container normally keeps the Windows network compartment alive.
// An opted-in Pod needs HNS to own it instead, so namespace creation must fail
// rather than fall back to a legacy namespace if ReadyOnCreate is unavailable.
func createWindowsSandboxNetNS(baseDir string, podAnnotations map[string]string) (*netns.NetNS, error) {
	skipPause, err := windowsSkipPauseContainerRequested(podAnnotations)
	if err != nil {
		return nil, err
	}
	if skipPause {
		return netns.NewNetNSWithReadyOnCreate()
	}
	return netns.NewNetNS(baseDir)
}

func (c *criService) setupNetnsWithinUserns(basedir string, cfg *runtime.UserNamespace) (*netns.NetNS, error) {
	return nil, errors.New("unsupported to setup netns within userns on windows platform")
}
