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

package main

import (
	"context"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/containerd/callscreen"
	"github.com/containerd/containerd/v2/core/remotes"
	"github.com/containerd/containerd/v2/core/remotes/docker"
	dockerconfig "github.com/containerd/containerd/v2/core/remotes/docker/config"
	"github.com/containerd/log"
)

func newScreenedResolver(ctx context.Context) (remotes.Resolver, error) {
	newDialer := func() *net.Dialer {
		return &net.Dialer{
			Timeout:       30 * time.Second,
			KeepAlive:     30 * time.Second,
			FallbackDelay: 300 * time.Millisecond,
		}
	}

	logDenial := func(ctx context.Context, d *callscreen.Denial) {
		fields := log.Fields{
			"reason": d.Reason.String(),
		}
		if d.Addr.IsValid() {
			fields["addr"] = d.Addr.String()
		}
		if d.Port != 0 {
			fields["port"] = d.Port
		}
		if d.Class != 0 {
			fields["class"] = d.Class.String()
		}
		log.G(ctx).WithFields(fields).Warn("destination policy: " + d.Error())
	}

	var (
		policiesMu sync.Mutex
		policies   = make(map[string]*callscreen.Policy)
	)
	hostOptions := dockerconfig.HostOptions{
		UpdateHostClient: func(info dockerconfig.HostClientInfo, client *http.Client) error {
			target := info.URL()

			policiesMu.Lock()
			policy, ok := policies[target]
			if !ok {
				var err error
				policy, err = callscreen.New(
					callscreen.WithTarget(target),
					callscreen.WithDialer(info.Dialer),
					callscreen.OnDenial(logDenial),
				)
				if err != nil {
					policiesMu.Unlock()
					return err
				}
				policies[target] = policy
			}
			policiesMu.Unlock()

			rt, err := policy.Wrap(client.Transport)
			if err != nil {
				return err
			}
			client.Transport = rt
			return nil
		},
	}

	descPolicy, err := callscreen.New(
		callscreen.WithDialer(newDialer()),
		callscreen.OnDenial(logDenial),
	)
	if err != nil {
		return nil, err
	}
	descTransport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           newDialer().DialContext,
		MaxIdleConns:          10,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 5 * time.Second,
	}
	descRT, err := descPolicy.Wrap(descTransport)
	if err != nil {
		return nil, err
	}

	return docker.NewResolver(docker.ResolverOptions{
		Hosts:               dockerconfig.ConfigureHosts(ctx, hostOptions),
		DescriptorURLClient: &http.Client{Transport: descRT},
	}), nil
}
