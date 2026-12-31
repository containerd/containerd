//go:build linux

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

package apparmor

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDefaultProfileAllowsUnconfinedStackedPeers(t *testing.T) {
	var buf bytes.Buffer
	err := generate(&data{Name: "cri-containerd.apparmor.d"}, &buf)
	assert.NoError(t, err)
	prof := buf.String()
	assert.Contains(t, prof, "signal (send,receive) peer=cri-containerd.apparmor.d//&unconfined,")
	assert.Contains(t, prof, "ptrace (trace,tracedby,read,readby) peer=cri-containerd.apparmor.d//&unconfined,")
	assert.Contains(t, prof, "signal (send,receive) peer=cri-containerd.apparmor.d,")
	assert.Contains(t, prof, "ptrace (trace,tracedby,read,readby) peer=cri-containerd.apparmor.d,")
	assert.NotContains(t, prof, "//&*")
}

func TestCleanProfileName(t *testing.T) {
	assert.Equal(t, cleanProfileName(""), "unconfined")
	assert.Equal(t, cleanProfileName("unconfined"), "unconfined")
	assert.Equal(t, cleanProfileName("unconfined (enforce)"), "unconfined")
	assert.Equal(t, cleanProfileName("docker-default"), "docker-default")
	assert.Equal(t, cleanProfileName("foo"), "foo")
	assert.Equal(t, cleanProfileName("foo (enforce)"), "foo")
}

func TestValidateProfileName(t *testing.T) {
	for _, name := range []string{
		"cri-containerd.apparmor.d",
		"docker-default",
		"k8s-apparmor-example-deny-write",
		"a.b_c-d+e",
		"/usr/bin/foo",
		"a/b",
	} {
		assert.NoError(t, validateProfileName(name), "validateProfileName(%q) should accept a literal name", name)
	}

	tests := []struct {
		name   string
		reason string
		want   string
	}{
		{"", "empty", "empty name"},
		{"stktest*", "star", "is not allowed"},
		{"stktest?", "question", "is not allowed"},
		{"stktest[0-9]", "bracket", "is not allowed"},
		{"stktest{a,b}", "brace", "is not allowed"},
		{"stktest^", "caret", "is not allowed"},
		{"two words", "space", "is not allowed"},
		{"a,b", "comma", "is not allowed"},
		{`a"b`, "quote", "is not allowed"},
		{"a\nnetwork,", "newline", "is not allowed"},
		{"stktest-*", "trailing-glob", "is not allowed"},
	}
	for _, tt := range tests {
		t.Run(tt.reason, func(t *testing.T) {
			err := validateProfileName(tt.name)
			assert.ErrorContains(t, err, tt.want, "validateProfileName(%q)", tt.name)
		})
	}
}

func TestValidateProfileNameNamesOffendingCharacter(t *testing.T) {
	err := validateProfileName("stktest*")
	assert.ErrorContains(t, err, `character '*'`)
}

// An accepted name has to reach the template unchanged: it is written into the
// peer= rules as a literal, with no escaping and no quoting. Path-style names
// qualify, because nothing in the generation path treats the name as a file
// pattern. The rendered policy is not compiled here, since apparmor_parser
// needs a writable policy cache and a kernel interface that CI runners do not
// provide, which is a property of the host rather than of the name.
func TestAcceptedProfileNameRendersAsLiteral(t *testing.T) {
	for _, name := range []string{
		"cri-containerd.apparmor.d",
		"docker-default",
		"k8s-apparmor-example-deny-write",
		"a.b_c-d+e",
		"/usr/bin/foo",
		"a/b",
	} {
		t.Run(name, func(t *testing.T) {
			assert.NoError(t, validateProfileName(name), "validateProfileName(%q)", name)

			p, err := loadData(name)
			require.NoError(t, err)

			var buf bytes.Buffer
			require.NoError(t, generate(p, &buf))
			assert.Contains(t, buf.String(), "peer="+name+",",
				"the name has to reach the peer= rules as a literal")
		})
	}
}

// profileNameChars must not contain any character that AARE reads as syntax, or
// a name composed only of accepted characters could still widen peer= rules.
func TestProfileNameCharsAreLiteral(t *testing.T) {
	// AARE metacharacters, plus the separators that break the rendered policy.
	for _, r := range "*?[]{}^\"\\, " {
		if strings.ContainsRune(profileNameChars, r) {
			t.Errorf("profileNameChars must not accept the AARE metacharacter %q", r)
		}
	}
	for _, r := range profileNameChars {
		assert.NoError(t, validateProfileName(string(r)),
			"every character in profileNameChars has to validate")
	}
}

func TestLoadDataRejectsInvalidProfileName(t *testing.T) {
	for _, name := range []string{
		"stktest*",
		"a\nnetwork,",
	} {
		_, err := loadData(name)
		assert.ErrorContains(t, err, "invalid default profile name", "loadData(%q)", name)
	}
}

func TestGenerateUsesLiteralProfileName(t *testing.T) {
	p, err := loadData("stktest-exact")
	assert.NoError(t, err)

	var buf bytes.Buffer
	assert.NoError(t, generate(p, &buf))
	prof := buf.String()

	assert.Contains(t, prof, "profile stktest-exact flags=")
	assert.Contains(t, prof, "signal (send,receive) peer=stktest-exact,")
	assert.Contains(t, prof, "signal (send,receive) peer=stktest-exact//&unconfined,")
	assert.Contains(t, prof, "ptrace (trace,tracedby,read,readby) peer=stktest-exact,")
}
