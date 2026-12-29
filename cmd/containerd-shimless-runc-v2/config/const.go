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

// Package config provides the default configuration constants
package config

// Protocol defines the communication protocol used by the shimless runtime
const Protocol = "shimless"

// TtrpcAddress specifies the Unix socket path for ttrpc communication with containerd
const TtrpcAddress = "/run/containerd/containerd.sock.ttrpc"

// ShimAddress defines the Unix socket address for the shimless runtime endpoint
const ShimAddress = "unix:///run/containerd/shimless.sock.ttrpc"

// RootDir specifies the default root directory for containerd persistent data storage
const RootDir = "/var/lib/containerd"

// StateDir defines the directory path for storing runtime task state information
const StateDir = "/run/containerd/io.containerd.runtime.v2.task"
