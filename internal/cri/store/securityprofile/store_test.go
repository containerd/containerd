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

package securityprofile

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	specs "github.com/opencontainers/runtime-spec/specs-go"
	merger "sigs.k8s.io/security-profiles-merger/seccomp"

	"github.com/stretchr/testify/require"
)

func TestReferenceDigest(t *testing.T) {
	for algorithm, length := range map[string]int{"sha256": 64, "sha384": 96, "sha512": 128} {
		want := algorithm + ":" + strings.Repeat("a", length)
		got, err := ReferenceDigest("registry.example/profile@" + want)
		require.NoError(t, err)
		require.Equal(t, want, got.String())
	}
}

func TestRejectArtifact(t *testing.T) {
	for name, data := range map[string]string{
		"repeated":          `{"defaultAction":"SCMP_ACT_ALLOW","defaultAction":"SCMP_ACT_ERRNO"}`,
		"unknown":           `{"defaultAction":"SCMP_ACT_ALLOW","typo":1}`,
		"case":              `{"DefaultAction":"SCMP_ACT_ALLOW"}`,
		"trailing":          `{"defaultAction":"SCMP_ACT_ALLOW"} {}`,
		"utf8":              "{\"defaultAction\":\"\xff\"}",
		"conflicting rules": `{"defaultAction":"SCMP_ACT_KILL_PROCESS","syscalls":[{"names":["read"],"action":"SCMP_ACT_ALLOW"},{"names":["read"],"action":"SCMP_ACT_ERRNO","args":[{"index":0,"value":1,"op":"SCMP_CMP_EQ"}]}]}`,
		"notify":            `{"defaultAction":"SCMP_ACT_NOTIFY"}`,
		"listener":          `{"defaultAction":"SCMP_ACT_ALLOW","listenerPath":"/run/listener"}`,
		"metadata":          `{"defaultAction":"SCMP_ACT_ALLOW","listenerMetadata":"test"}`,
		"wait":              `{"defaultAction":"SCMP_ACT_ALLOW","flags":["SECCOMP_FILTER_FLAG_WAIT_KILLABLE_RECV"]}`,
		"errno":             `{"defaultAction":"SCMP_ACT_ERRNO","defaultErrnoRet":4096}`,
		"size":              strings.Repeat(" ", MaxSize+1),
		"tar":               "not a JSON blob",
	} {
		t.Run(name, func(t *testing.T) { _, err := Decode([]byte(data)); require.Error(t, err) })
	}
	for _, ref := range []string{"registry.example/profile:latest", "", "../profile"} {
		_, err := ReferenceDigest(ref)
		require.Error(t, err)
	}
}

func TestArtifactValidationLimits(t *testing.T) {
	tests := map[string]*specs.LinuxSeccomp{}
	entries := &specs.LinuxSeccomp{DefaultAction: specs.ActErrno}
	for i := 0; i <= merger.MaxArtifactEntriesPerSyscall; i++ {
		entries.Syscalls = append(entries.Syscalls, specs.LinuxSyscall{Names: []string{"read"}, Action: specs.ActAllow})
	}
	tests["entries per syscall"] = entries
	names := &specs.LinuxSeccomp{DefaultAction: specs.ActErrno, Syscalls: []specs.LinuxSyscall{{Action: specs.ActAllow}}}
	for i := 0; i <= merger.MaxArtifactNamesPerEntry; i++ {
		names.Syscalls[0].Names = append(names.Syscalls[0].Names, fmt.Sprintf("syscall%d", i))
	}
	tests["names per entry"] = names
	clauses := &specs.LinuxSeccomp{DefaultAction: specs.ActErrno, Syscalls: []specs.LinuxSyscall{{Names: []string{"read"}, Action: specs.ActAllow}}}
	for i := 0; i <= merger.MaxArtifactClausesPerSyscall; i++ {
		clauses.Syscalls[0].Args = append(clauses.Syscalls[0].Args, specs.LinuxSeccompArg{Index: 0, Value: uint64(i), Op: specs.OpEqualTo})
	}
	tests["rules per syscall"] = clauses
	total := &specs.LinuxSeccomp{DefaultAction: specs.ActErrno}
	for i := 0; i <= merger.MaxArtifactClauses/merger.MaxArtifactNamesPerEntry; i++ {
		entry := specs.LinuxSyscall{Action: specs.ActAllow}
		for j := 0; j < merger.MaxArtifactNamesPerEntry; j++ {
			entry.Names = append(entry.Names, fmt.Sprintf("syscall%d", i*merger.MaxArtifactNamesPerEntry+j))
		}
		total.Syscalls = append(total.Syscalls, entry)
	}
	tests["rules per profile"] = total
	tests["32 bit argument"] = &specs.LinuxSeccomp{DefaultAction: specs.ActErrno, Architectures: []specs.Arch{specs.ArchX86}, Syscalls: []specs.LinuxSyscall{{Names: []string{"read"}, Action: specs.ActAllow, Args: []specs.LinuxSeccompArg{{Index: 0, Value: 1 << 32, Op: specs.OpEqualTo}}}}}
	expected := map[string]error{
		"entries per syscall": merger.ErrTooManyEntries,
		"names per entry":     merger.ErrTooManyNames,
		"rules per syscall":   merger.ErrTooManyClauses,
		"rules per profile":   merger.ErrTooManyProfileClauses,
		"32 bit argument":     merger.ErrValueTooWide,
	}
	for name, profile := range tests {
		t.Run(name, func(t *testing.T) {
			data, err := json.Marshal(profile)
			require.NoError(t, err)
			require.Less(t, len(data), MaxSize)
			_, err = Decode(data)
			require.ErrorIs(t, err, expected[name])
		})
	}
}
