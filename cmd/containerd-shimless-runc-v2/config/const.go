// Package config provides the default configuration constants
package config

// Protocl defines the communication protocol used by the shimless runtime
const Protocl = "shimless"

// TtrpcAddress specifies the Unix socket path for ttrpc communication with containerd
const TtrpcAddress = "/run/containerd/containerd.sock.ttrpc"

// ShimAddress defines the Unix socket address for the shimless runtime endpoint
const ShimAddress = "unix:///run/containerd/shimless.sock.ttrpc"

// RootDir specifies the default root directory for containerd persistent data storage
const RootDir = "/var/lib/containerd"

// StateDir defines the directory path for storing runtime task state information
const StateDir = "/run/containerd/io.containerd.runtime.v2.task"
