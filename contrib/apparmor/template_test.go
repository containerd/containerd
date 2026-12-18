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
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDefaultProfileAllowsStackedPeers(t *testing.T) {
	var buf bytes.Buffer
	err := generate(&data{Name: "cri-containerd.apparmor.d", DaemonProfile: "unconfined"}, &buf)
	require.NoError(t, err)
	profile := buf.String()

	for _, rule := range []string{
		"signal (send,receive) peer=%s,",
		"ptrace (trace,tracedby,read,readby) peer=%s,",
	} {
		for _, peer := range []string{
			"cri-containerd.apparmor.d",
			"cri-containerd.apparmor.d//&**",
			"**//&cri-containerd.apparmor.d",
			"**//&cri-containerd.apparmor.d//&**",
		} {
			assert.Contains(t, profile, fmt.Sprintf(rule, peer))
		}
	}

	for _, line := range strings.Split(profile, "\n") {
		_, peer, ok := strings.Cut(line, "peer=")
		if !ok || !strings.Contains(peer, "//&") {
			continue
		}
		// A single * stops at "/" and would miss path-named profiles.
		assert.NotContains(t, strings.ReplaceAll(peer, "**", ""), "*", line)
	}
}

func TestCleanProfileName(t *testing.T) {
	assert.Equal(t, cleanProfileName(""), "unconfined")
	assert.Equal(t, cleanProfileName("unconfined"), "unconfined")
	assert.Equal(t, cleanProfileName("unconfined (enforce)"), "unconfined")
	assert.Equal(t, cleanProfileName("docker-default"), "docker-default")
	assert.Equal(t, cleanProfileName("foo"), "foo")
	assert.Equal(t, cleanProfileName("foo (enforce)"), "foo")
}
