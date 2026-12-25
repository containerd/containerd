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

package ocispec

import (
	"encoding/json"

	"github.com/containerd/typeurl/v2"
	"github.com/opencontainers/runtime-spec/specs-go"
	"google.golang.org/protobuf/types/known/anypb"
)

// Marshal preserves explicitly empty seccomp flags in the runtime spec.
func Marshal(s *specs.Spec) (*anypb.Any, error) {
	if s == nil || s.Linux == nil || s.Linux.Seccomp == nil || s.Linux.Seccomp.Flags == nil || len(s.Linux.Seccomp.Flags) != 0 {
		return typeurl.MarshalAnyToProto(s)
	}

	// runtime-spec uses omitempty, but omitting flags lets runtimes enable
	// SPEC_ALLOW. Shadow only that field, keeping the original spec type URL.
	url, err := typeurl.TypeURL(s)
	if err != nil {
		return nil, err
	}
	type seccomp struct {
		*specs.LinuxSeccomp
		Flags []specs.LinuxSeccompFlag `json:"flags"`
	}
	type linux struct {
		*specs.Linux
		Seccomp seccomp `json:"seccomp"`
	}
	data, err := json.Marshal(struct {
		*specs.Spec
		Linux linux `json:"linux"`
	}{
		Spec: s,
		Linux: linux{
			Linux:   s.Linux,
			Seccomp: seccomp{LinuxSeccomp: s.Linux.Seccomp, Flags: s.Linux.Seccomp.Flags},
		},
	})
	if err != nil {
		return nil, err
	}
	return &anypb.Any{TypeUrl: url, Value: data}, nil
}
