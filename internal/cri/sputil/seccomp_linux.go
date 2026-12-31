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
	"errors"
	"fmt"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/errdefs"
	"github.com/containerd/log"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	merger "sigs.k8s.io/security-profiles-merger/seccomp"

	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/containerd/containerd/v2/contrib/seccomp"
	"github.com/containerd/containerd/v2/pkg/oci"
)

const (
	maxMergeDiffLogBytes = 4096
	mergeDiffTruncation  = " ... [diff truncated]"
)

func truncateMergeDiff(diff string) string {
	if len(diff) <= maxMergeDiffLogBytes {
		return diff
	}
	limit := maxMergeDiffLogBytes - len(mergeDiffTruncation)
	for limit > 0 && !utf8.ValidString(diff[:limit]) {
		limit--
	}
	return diff[:limit] + mergeDiffTruncation
}

// Bound the input to FormatDiff: a single long syscall name can be repeated
// for every argument alternative. Count a lower bound on formatted bytes so
// that small diffs retain the merger's exact formatting.
func formatMergeDiff(diff merger.ProfileDiff) string {
	if diff.Syscalls == nil {
		return truncateMergeDiff(merger.FormatDiff(&diff))
	}
	calls := *diff.Syscalls
	diff.Syscalls = &calls
	remaining := maxMergeDiffLogBytes
	prefix := func(entries []merger.SyscallEntry) []merger.SyscallEntry {
		for i, entry := range entries {
			remaining -= len(entry.Name) + len(entry.Action) + len(entry.Args) + 3
			if remaining < 0 {
				return entries[:i]
			}
		}
		return entries
	}
	calls.Removed = prefix(calls.Removed)
	calls.Added = prefix(calls.Added)
	for i, change := range calls.Changed {
		remaining -= len(change.Name) + 4
		for _, details := range [][]merger.SyscallDetail{change.Left, change.Right} {
			for _, detail := range details {
				remaining -= len(detail.Action) + len(detail.Args)
				if remaining < 0 {
					break
				}
			}
		}
		if remaining < 0 {
			calls.Changed = calls.Changed[:i]
			break
		}
	}
	formatted := merger.FormatDiff(&diff)
	if remaining < 0 {
		formatted += mergeDiffTruncation
	}
	return truncateMergeDiff(formatted)
}

func GenerateSeccompSecurityProfile(profilePath string, unsetProfilePath string) (*runtime.SecurityProfile, error) {
	if profilePath != "" {
		return generateSecurityProfile(profilePath)
	}
	if unsetProfilePath != "" {
		return generateSecurityProfile(unsetProfilePath)
	}
	return nil, nil
}

// GenerateSeccompSpecOpts generates containerd SpecOpts for seccomp.
func GenerateSeccompSpecOpts(sp *runtime.SecurityProfile, privileged, seccompEnabled bool, loader ProfileLoader, name string) (oci.SpecOpts, error) {
	if err := ValidateOCIFields(sp, true, privileged); err != nil {
		return nil, err
	}
	if privileged {
		// Do not set seccomp profile when container is privileged
		return nil, nil
	}
	if !seccompEnabled {
		if sp != nil {
			if sp.ProfileType != runtime.SecurityProfile_Unconfined {
				return nil, errors.New("seccomp is not supported")
			}
		}
		return nil, nil
	}

	if sp == nil {
		return nil, nil
	}

	if sp.ProfileType != runtime.SecurityProfile_Localhost && sp.LocalhostRef != "" {
		return nil, errors.New("seccomp config invalid LocalhostRef must only be set if ProfileType is Localhost")
	}
	switch sp.ProfileType {
	case runtime.SecurityProfile_OCI:
		if loader == nil {
			return nil, errors.New("security profile loader is unavailable")
		}
		return func(ctx context.Context, _ oci.Client, _ *containers.Container, s *specs.Spec) error {
			artifact, err := loader.LoadSecurityProfile(sp.OciRef)
			if err != nil {
				if errdefs.IsNotFound(err) {
					return status.Errorf(codes.InvalidArgument, "load OCI seccomp profile %q: %v", sp.OciRef, err)
				}
				return fmt.Errorf("load OCI seccomp profile: %w", err)
			}
			var baseline *specs.LinuxSeccomp
			baseName := "RuntimeDefault"
			if base := sp.BaseProfile; base != nil && base.Type == runtime.SecurityProfileBase_Localhost {
				data, err := os.ReadFile(base.LocalhostRef)
				if err != nil {
					return status.Errorf(codes.InvalidArgument, "load seccomp base profile: %v", err)
				}
				var local specs.LinuxSeccomp
				if err := json.Unmarshal(data, &local); err != nil {
					return status.Errorf(codes.InvalidArgument, "decode seccomp base profile: %v", err)
				}
				baseline = &local
				baseName = base.LocalhostRef
			} else {
				baseline = seccomp.DefaultProfile(s)
			}
			effective, err := merger.Intersect(baseline, artifact)
			if err != nil {
				return fmt.Errorf("merge OCI seccomp profile: %w", err)
			}
			diff, err := merger.Diff(artifact, effective)
			if err != nil {
				return fmt.Errorf("compare OCI seccomp profile: %w", err)
			}
			if !diff.Equal {
				constrainedMerges.Inc()
				formattedDiff := formatMergeDiff(*diff)
				log.G(ctx).WithFields(log.Fields{
					"container": name, "profile": sp.OciRef, "base_profile": baseName,
					"message_id": "SecurityProfileMergeConstrained",
				}).Warnf("SecurityProfileMergeConstrained: %s", formattedDiff)
			}
			if s.Linux == nil {
				s.Linux = &specs.Linux{}
			}
			s.Linux.Seccomp = effective
			return nil
		}, nil
	case runtime.SecurityProfile_Unconfined:
		// Do not set seccomp profile.
		return nil, nil
	case runtime.SecurityProfile_RuntimeDefault:
		return seccomp.WithDefaultProfile(), nil
	case runtime.SecurityProfile_Localhost:
		// trimming the localhost/ prefix just in case even though it should not
		// be necessary with the new SecurityProfile struct
		return seccomp.WithProfile(strings.TrimPrefix(sp.LocalhostRef, profileNamePrefix)), nil
	default:
		return nil, errors.New("seccomp unknown ProfileType")
	}
}
