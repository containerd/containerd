//go:build !linux

package server

import (
	"context"
	"fmt"

	"github.com/containerd/errdefs"
)

// SetCriuState persists the CRIU state annotation into the container OCI spec.
// The OCI spec helpers it relies on are linux-only, so other platforms report
// the operation as unsupported instead of failing to build.
func SetCriuState(ctx context.Context, configPath, criuState string) error {
	return fmt.Errorf("SetCriuState is not supported on this platform: %w", errdefs.ErrNotImplemented)
}
