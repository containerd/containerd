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

package pprof

import (
	"context"
	"net/http"
	"testing"

	"github.com/urfave/cli/v3"
)

type profileTransport struct {
	seconds string
}

func (tr *profileTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	tr.seconds = req.URL.Query().Get("seconds")
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
}

func TestCPUProfileSeconds(t *testing.T) {
	for _, tc := range []struct {
		duration string
		want     string
	}{
		{"1m", "60"},
		{"1000000s", "1000000"},
		{"1.5s", ""},
		{"0s", ""},
		{"-1s", ""},
	} {
		t.Run(tc.duration, func(t *testing.T) {
			tr := &profileTransport{}
			cmd := &cli.Command{
				Flags: pprofProfileCommand.Flags,
				Action: func(_ context.Context, cmd *cli.Command) error {
					return CPUProfile(cmd, func(*cli.Command) (*http.Client, error) {
						return &http.Client{Transport: tr}, nil
					})
				},
			}
			err := cmd.Run(t.Context(), []string{"profile", "--seconds=" + tc.duration})
			if (err != nil) != (tc.want == "") {
				t.Fatalf("unexpected result for --seconds=%s: %v", tc.duration, err)
			}
			if tr.seconds != tc.want {
				t.Errorf("got seconds=%q, want %q", tr.seconds, tc.want)
			}
		})
	}
}
