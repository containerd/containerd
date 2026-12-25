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

package content

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"

	containerd "github.com/containerd/containerd/v2/client"
)

func TestNewFetchConfigMaxConcurrentDownloads(t *testing.T) {
	for _, tc := range []struct {
		name      string
		args      []string
		wantLimit int
	}{
		{
			name: "unset",
			args: []string{"pull", "docker.io/library/busybox:latest"},
		},
		{
			name: "zero",
			args: []string{"pull", "--max-concurrent-downloads", "0", "docker.io/library/busybox:latest"},
		},
		{
			name:      "set",
			args:      []string{"pull", "--max-concurrent-downloads", "2", "docker.io/library/busybox:latest"},
			wantLimit: 2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var rCtx containerd.RemoteContext
			// "ctr images pull --local" declares this flag and builds its
			// fetch config with NewFetchConfig.
			cmd := &cli.Command{
				Name:  "pull",
				Flags: []cli.Flag{&cli.IntFlag{Name: "max-concurrent-downloads"}},
				Action: func(ctx context.Context, cmd *cli.Command) error {
					config, err := NewFetchConfig(ctx, cmd)
					if err != nil {
						return err
					}
					for _, o := range config.RemoteOpts {
						if err := o(nil, &rCtx); err != nil {
							return err
						}
					}
					return nil
				},
			}
			require.NoError(t, cmd.Run(context.Background(), tc.args))

			assert.Equal(t, tc.wantLimit, rCtx.MaxConcurrentDownloads)
			if tc.wantLimit == 0 {
				assert.Nil(t, rCtx.DownloadLimiter)
				return
			}
			require.NotNil(t, rCtx.DownloadLimiter)
			assert.True(t, rCtx.DownloadLimiter.TryAcquire(int64(tc.wantLimit)))
			assert.False(t, rCtx.DownloadLimiter.TryAcquire(1), "limiter allows more than %d downloads", tc.wantLimit)
		})
	}
}
