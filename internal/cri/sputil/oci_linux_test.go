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

package sputil

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/containerd/containerd/v2/contrib/seccomp"
	"github.com/containerd/errdefs"
	digest "github.com/opencontainers/go-digest"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
	merger "sigs.k8s.io/security-profiles-merger/seccomp"
)

type testProfileLoader struct {
	profile *specs.LinuxSeccomp
	err     error
}

func (l testProfileLoader) LoadSecurityProfile(string) (*specs.LinuxSeccomp, error) {
	return l.profile, l.err
}

func TestOCISeccompMerge(t *testing.T) {
	for _, local := range []bool{false, true} {
		t.Run(map[bool]string{false: "default base", true: "local base replaces default"}[local], func(t *testing.T) {
			artifact := &specs.LinuxSeccomp{DefaultAction: specs.ActAllow, Syscalls: []specs.LinuxSyscall{{Names: []string{"getppid"}, Action: specs.ActErrno}}}
			profile := &runtime.SecurityProfile{ProfileType: runtime.SecurityProfile_OCI, OciRef: "registry.example/profile@" + digest.FromString("manifest").String()}
			s := &specs.Spec{Linux: &specs.Linux{}, Process: &specs.Process{Capabilities: &specs.LinuxCapabilities{}}}
			baseline := seccomp.DefaultProfile(s)
			if local {
				localProfile := &specs.LinuxSeccomp{DefaultAction: specs.ActAllow, Syscalls: []specs.LinuxSyscall{{Names: []string{"getpid"}, Action: specs.ActErrno}}}
				data, err := json.Marshal(localProfile)
				require.NoError(t, err)
				path := filepath.Join(t.TempDir(), "base.json")
				require.NoError(t, os.WriteFile(path, data, 0600))
				profile.BaseProfile = &runtime.SecurityProfileBase{Type: runtime.SecurityProfileBase_Localhost, LocalhostRef: path}
				baseline = localProfile
			}
			expected, err := merger.Intersect(baseline, artifact)
			require.NoError(t, err)
			option, err := GenerateSeccompSpecOpts(profile, false, true, testProfileLoader{profile: artifact}, "test")
			require.NoError(t, err)
			require.NoError(t, option(context.Background(), nil, nil, s))
			require.Equal(t, expected, s.Linux.Seccomp)
			// The overlay cannot grant what the selected base denies.
			diff, err := merger.Diff(artifact, s.Linux.Seccomp)
			require.NoError(t, err)
			require.False(t, diff.Equal)
			require.NotSame(t, artifact, s.Linux.Seccomp)
			action := func(name string) specs.LinuxSeccompAction {
				for _, rule := range s.Linux.Seccomp.Syscalls {
					if slices.Contains(rule.Names, name) {
						require.Empty(t, rule.Args)
						return rule.Action
					}
				}
				return s.Linux.Seccomp.DefaultAction
			}
			require.Equal(t, specs.ActAllow, action("read"))
			require.Equal(t, specs.ActErrno, action("getppid")) // overlay denial
			if local {
				require.Equal(t, specs.ActAllow, action("mount"))
				require.Equal(t, specs.ActErrno, action("getpid"))
			} else {
				require.Equal(t, specs.ActErrno, action("mount"))
				require.Equal(t, specs.ActAllow, action("getpid"))
			}
		})
	}
}

func TestOCISeccompInvalidProfileErrors(t *testing.T) {
	ref := "registry.example/profile@" + digest.FromString("missing-profile").String()
	profile := &runtime.SecurityProfile{ProfileType: runtime.SecurityProfile_OCI, OciRef: ref}
	spec := &specs.Spec{
		Linux:   &specs.Linux{},
		Process: &specs.Process{Capabilities: &specs.LinuxCapabilities{}},
	}
	option, err := GenerateSeccompSpecOpts(profile, false, true, testProfileLoader{err: errdefs.ErrNotFound}, "test")
	require.NoError(t, err)
	err = option(context.Background(), nil, nil, spec)
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	profile.BaseProfile = &runtime.SecurityProfileBase{
		Type:         runtime.SecurityProfileBase_Localhost,
		LocalhostRef: filepath.Join(t.TempDir(), "missing.json"),
	}
	option, err = GenerateSeccompSpecOpts(profile, false, true, testProfileLoader{profile: &specs.LinuxSeccomp{DefaultAction: specs.ActAllow}}, "test")
	require.NoError(t, err)
	err = option(context.Background(), nil, nil, spec)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}
