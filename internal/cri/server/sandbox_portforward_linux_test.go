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
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"

	criconfig "github.com/containerd/containerd/v2/internal/cri/config"
	sandboxstore "github.com/containerd/containerd/v2/internal/cri/store/sandbox"
	"github.com/containerd/containerd/v2/pkg/netns"
	"github.com/containerd/containerd/v2/pkg/testutil"
)

func TestDialPodIPs(t *testing.T) {
	// Start a local TCP listener to serve as a mock target.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()

	_, portStr, err := net.SplitHostPort(l.Addr().String())
	require.NoError(t, err)
	portInt, err := strconv.Atoi(portStr)
	require.NoError(t, err)
	port := int32(portInt)

	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			conn.Close()
		}
	}()

	t.Run("Success", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		conn, err := dialPodIPs(ctx, []string{"127.0.0.1"}, port)
		require.NoError(t, err)
		assert.NotNil(t, conn)
		if conn != nil {
			conn.Close()
		}
	})

	t.Run("Fallback", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		// 127.0.0.254 on a non-listening port will fail, falling back to 127.0.0.1
		// Use a port where nothing is listening for 127.0.0.254, or an IP that fails quickly
		conn, err := dialPodIPs(ctx, []string{"127.0.0.254", "127.0.0.1"}, port)
		require.NoError(t, err)
		assert.NotNil(t, conn)
		if conn != nil {
			conn.Close()
		}
	})

	t.Run("NoPodIPsProvided", func(t *testing.T) {
		ctx := context.Background()
		_, err := dialPodIPs(ctx, nil, port)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no pod IPs provided")

		_, err = dialPodIPs(ctx, []string{""}, port)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no pod IPs provided")
	})

	t.Run("AllFailed", func(t *testing.T) {
		// Pick an unlistened port
		unlistenedListener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		_, unlistenedPortStr, err := net.SplitHostPort(unlistenedListener.Addr().String())
		require.NoError(t, err)
		unlistenedPortInt, err := strconv.Atoi(unlistenedPortStr)
		require.NoError(t, err)
		unlistenedPort := int32(unlistenedPortInt)
		// Close listener so port is free but not accepting connections
		unlistenedListener.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
		defer cancel()

		_, err = dialPodIPs(ctx, []string{"127.0.0.1"}, unlistenedPort)
		require.Error(t, err)
	})

	t.Run("CanceledContext", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		_, err := dialPodIPs(ctx, []string{"127.0.0.1"}, port)
		require.Error(t, err)
	})
}

func TestDialLocalhost(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()

	_, portStr, err := net.SplitHostPort(l.Addr().String())
	require.NoError(t, err)
	portInt, err := strconv.Atoi(portStr)
	require.NoError(t, err)
	port := int32(portInt)

	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			conn.Close()
		}
	}()

	t.Run("Success", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		conn, err := dialLocalhost(ctx, port)
		require.NoError(t, err)
		assert.NotNil(t, conn)
		if conn != nil {
			conn.Close()
		}
	})

	t.Run("Failure", func(t *testing.T) {
		unlistedL, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		_, unlistenedPortStr, err := net.SplitHostPort(unlistedL.Addr().String())
		require.NoError(t, err)
		unlistenedPortInt, err := strconv.Atoi(unlistenedPortStr)
		require.NoError(t, err)
		unlistedL.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
		defer cancel()

		_, err = dialLocalhost(ctx, int32(unlistenedPortInt))
		require.Error(t, err)
	})
}

func TestSkipLocalhostForPortForward(t *testing.T) {
	testCases := []struct {
		name          string
		skipLocalhost bool
		isolated      bool
		podIPs        []string
		expectedError string
	}{
		{
			name:          "opted-in runtime with pod IPs skips localhost",
			skipLocalhost: true,
			podIPs:        []string{"10.244.0.5"},
		},
		{
			name:          "opted-in runtime without pod IPs returns an error",
			skipLocalhost: true,
			podIPs:        nil,
			expectedError: "configured to skip localhost requires a pod IP",
		},
		{
			name:          "opted-in runtime with isolated network is unsupported",
			skipLocalhost: true,
			isolated:      true,
			podIPs:        []string{"10.244.0.5"},
			expectedError: "port forwarding network-isolated sandboxes is not supported",
		},
		{
			name:          "default runtime with pod IPs does not skip localhost",
			skipLocalhost: false,
			podIPs:        []string{"10.244.0.5"},
		},
		{
			name:          "default runtime without pod IPs does not skip localhost",
			skipLocalhost: false,
			podIPs:        nil,
		},
		{
			name:     "default runtime with isolated network uses localhost",
			isolated: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateSkipLocalhostForPortForward(tc.skipLocalhost, tc.isolated, tc.podIPs)
			if tc.expectedError != "" {
				assert.ErrorContains(t, err, tc.expectedError)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestPortForwardNetworkIsolatedSkipLocalhost(t *testing.T) {
	c := newTestCRIService()
	c.config.ContainerdConfig.DefaultRuntimeName = "vm"
	c.config.ContainerdConfig.Runtimes = map[string]criconfig.Runtime{
		"vm": {Type: "vm", SkipLocalhostForPortForward: true},
	}
	sandbox := sandboxstore.NewSandbox(sandboxstore.Metadata{
		ID:     "isolated",
		Config: &runtime.PodSandboxConfig{PodNetwork: runtime.PodNetwork_POD_NETWORK_ISOLATED},
		IP:     "127.0.0.1",
	}, sandboxstore.Status{})
	sandbox.NetNS = netns.LoadNetNS("/proc/self/ns/net")
	require.NoError(t, c.sandboxStore.Add(sandbox))

	err := c.portForward(context.Background(), sandbox.ID, 8080, nil)
	require.ErrorContains(t, err, "port forwarding network-isolated sandboxes is not supported when localhost is skipped")
}

func TestPortForwardNetworkNamespaceRouting(t *testing.T) {
	testutil.RequiresRoot(t)

	for _, tc := range []struct {
		name          string
		skipLocalhost bool
		sandboxIP     string
		want          string
	}{
		{name: "host pod IP skips sandbox localhost", skipLocalhost: true, sandboxIP: "127.0.0.1", want: "host"},
		{name: "sandbox pod IP fallback", sandboxIP: "127.0.0.2", want: "sandbox"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sandboxNS, err := netns.NewNetNS(t.TempDir())
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, sandboxNS.Remove()) })

			hostListener, err := net.Listen("tcp4", "127.0.0.2:0")
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, hostListener.Close()) })
			port := hostListener.Addr().(*net.TCPAddr).Port

			var sandboxListener net.Listener
			err = sandboxNS.Do(func(_ ns.NetNS) error {
				lo, err := netlink.LinkByName("lo")
				if err != nil {
					return err
				}
				if err := netlink.LinkSetUp(lo); err != nil {
					return err
				}
				sandboxListener, err = net.Listen("tcp4", fmt.Sprintf("%s:%d", tc.sandboxIP, port))
				return err
			})
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, sandboxListener.Close()) })

			serveErr := make(chan error, 1)
			for listener, message := range map[net.Listener]string{hostListener: "host", sandboxListener: "sandbox"} {
				go func() {
					conn, err := listener.Accept()
					if err != nil {
						return
					}
					defer conn.Close()
					_, err = io.WriteString(conn, message)
					serveErr <- err
				}()
			}

			c := newTestCRIService()
			c.config.ContainerdConfig.DefaultRuntimeName = "test"
			c.config.ContainerdConfig.Runtimes = map[string]criconfig.Runtime{
				"test": {Type: "test", SkipLocalhostForPortForward: tc.skipLocalhost},
			}
			sandbox := sandboxstore.NewSandbox(sandboxstore.Metadata{
				ID: "sandbox", Config: &runtime.PodSandboxConfig{}, IP: "127.0.0.2",
			}, sandboxstore.Status{})
			sandbox.NetNS = sandboxNS
			require.NoError(t, c.sandboxStore.Add(sandbox))

			client, server := net.Pipe()
			defer client.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- c.portForward(ctx, sandbox.ID, int32(port), server) }()
			require.NoError(t, client.SetReadDeadline(time.Now().Add(5*time.Second)))
			got := make([]byte, len(tc.want))
			_, err = io.ReadFull(client, got)
			require.NoError(t, err)
			assert.Equal(t, tc.want, string(got))
			require.NoError(t, <-serveErr)
			require.NoError(t, client.Close())
			require.NoError(t, <-done)
		})
	}
}

func TestUnsupportedHostNetworkRuntime(t *testing.T) {
	testCases := []struct {
		name          string
		skipLocalhost bool
		networkMode   runtime.NamespaceMode
		expected      bool
	}{
		{
			name:          "opted-in runtime with host network is unsupported",
			skipLocalhost: true,
			networkMode:   runtime.NamespaceMode_NODE,
			expected:      true,
		},
		{
			name:          "opted-in runtime with pod network is supported",
			skipLocalhost: true,
			networkMode:   runtime.NamespaceMode_POD,
			expected:      false,
		},
		{
			name:          "default runtime with host network is supported",
			skipLocalhost: false,
			networkMode:   runtime.NamespaceMode_NODE,
			expected:      false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			config := &runtime.PodSandboxConfig{
				Linux: &runtime.LinuxPodSandboxConfig{
					SecurityContext: &runtime.LinuxSandboxSecurityContext{
						NamespaceOptions: &runtime.NamespaceOption{
							Network: tc.networkMode,
						},
					},
				},
			}
			assert.Equal(t, tc.expected, isUnsupportedHostNetworkPortForward(config, tc.skipLocalhost))
		})
	}
}

func TestLocalhostFailureFallbackToPodIP(t *testing.T) {
	// Start a listener on 127.0.0.1 to simulate the pod IP endpoint succeeding
	podListener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer podListener.Close()

	_, podPortStr, err := net.SplitHostPort(podListener.Addr().String())
	require.NoError(t, err)
	podPortInt, err := strconv.Atoi(podPortStr)
	require.NoError(t, err)
	port := int32(podPortInt)

	go func() {
		for {
			conn, err := podListener.Accept()
			if err != nil {
				return
			}
			conn.Close()
		}
	}()

	// Reserved unlistened port for localhost failure simulation
	unlistedL, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	_, unlistedPortStr, err := net.SplitHostPort(unlistedL.Addr().String())
	require.NoError(t, err)
	unlistedPortInt, err := strconv.Atoi(unlistedPortStr)
	require.NoError(t, err)
	unlistedL.Close()

	unlistedPort := int32(unlistedPortInt)

	t.Run("Localhost Fails and Fallback to Pod IP Succeeds", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		// 1. Attempt dialLocalhost on unlistened port -> should fail
		_, err := dialLocalhost(ctx, unlistedPort)
		require.Error(t, err)

		// 2. Fall back to dialPodIPs on listening port -> should succeed
		conn, err := dialPodIPs(ctx, []string{"127.0.0.1"}, port)
		require.NoError(t, err)
		assert.NotNil(t, conn)
		if conn != nil {
			conn.Close()
		}
	})
}
