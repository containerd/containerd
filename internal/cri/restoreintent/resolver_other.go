//go:build !linux

package restoreintent

import (
	"fmt"

	"github.com/containerd/errdefs"
)

func Resolve(root, digest string) (string, error) {
	return "", fmt.Errorf("trusted restore resolver is only available on Linux: %w", errdefs.ErrFailedPrecondition)
}
