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
	"testing"

	"github.com/containerd/errdefs"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/containerd/containerd/v2/internal/cri/annotations"
)

func TestWindowsSkipPauseContainerRequested(t *testing.T) {
	service := newTestCRIService()
	if err := service.initPlatform(); err != nil {
		t.Fatal(err)
	}
	if service.createSandboxNetNS == nil {
		t.Fatal("Windows CRI service did not register its namespace creator")
	}

	for _, testCase := range []struct {
		name    string
		value   string
		present bool
		want    bool
		invalid bool
	}{
		{name: "absent"},
		{name: "false", value: "false", present: true},
		{name: "true", value: "true", present: true, want: true},
		{name: "uppercase", value: "TRUE", present: true, invalid: true},
		{name: "empty", present: true, invalid: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			var podAnnotations map[string]string
			if testCase.present {
				podAnnotations = map[string]string{annotations.WindowsSkipPauseContainer: testCase.value}
			}
			if testCase.invalid {
				if namespace, err := service.createSandboxNetNS("unused", podAnnotations); namespace != nil || !errors.Is(err, errdefs.ErrInvalidArgument) {
					t.Fatalf("invalid request returned namespace=%v, err=%v", namespace, err)
				}
				return
			}
			if requested, err := windowsSkipPauseContainerRequested(podAnnotations); err != nil || requested != testCase.want {
				t.Fatalf("requested=%t, err=%v, want %t", requested, err, testCase.want)
			}
		})
	}
}

func TestWindowsHostNetwork(t *testing.T) {
	tests := []struct {
		name     string
		c        *runtime.PodSandboxConfig
		expected bool
	}{
		{
			name: "when host process is false returns false",
			c: &runtime.PodSandboxConfig{
				Windows: &runtime.WindowsPodSandboxConfig{
					SecurityContext: &runtime.WindowsSandboxSecurityContext{
						HostProcess: false,
					},
				},
			},
			expected: false,
		},
		{
			name: "when host process is true return true",
			c: &runtime.PodSandboxConfig{
				Windows: &runtime.WindowsPodSandboxConfig{
					SecurityContext: &runtime.WindowsSandboxSecurityContext{
						HostProcess: true,
					},
				},
			},
			expected: true,
		},
		{
			name: "when no host process return false",
			c: &runtime.PodSandboxConfig{
				Windows: &runtime.WindowsPodSandboxConfig{
					SecurityContext: &runtime.WindowsSandboxSecurityContext{},
				},
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if hostNetwork(tt.c) != tt.expected {
				t.Errorf("failed hostNetwork got %t expected %t", hostNetwork(tt.c), tt.expected)
			}
		})
	}
}
