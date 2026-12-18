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

	hcsshimannotations "github.com/Microsoft/hcsshim/pkg/annotations"
	"github.com/containerd/containerd/v2/pkg/netns"
	"github.com/containerd/errdefs"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func (c *criService) bringUpLoopback(string) error {
	return nil
}

func windowsReadyOnCreateRequested(config *runtime.PodSandboxConfig) (bool, error) {
	value, present := config.GetAnnotations()[hcsshimannotations.WCOWReadyOnCreate]
	if !present || value == "false" {
		return false, nil
	}
	if value == "true" {
		return true, nil
	}
	return false, fmt.Errorf("invalid %s annotation %q: expected true or false: %w", hcsshimannotations.WCOWReadyOnCreate, value, errdefs.ErrInvalidArgument)
}

func createSandboxNetNS(baseDir string, config *runtime.PodSandboxConfig) (*netns.NetNS, bool, error) {
	requested, err := windowsReadyOnCreateRequested(config)
	if err != nil {
		return nil, false, err
	}
	if requested {
		namespace, err := netns.NewNetNSWithReadyOnCreate()
		return namespace, err == nil, err
	}
	namespace, err := netns.NewNetNS(baseDir)
	return namespace, false, err
}

func (c *criService) setupNetnsWithinUserns(basedir string, cfg *runtime.UserNamespace) (*netns.NetNS, error) {
	return nil, errors.New("unsupported to setup netns within userns on windows platform")
}
