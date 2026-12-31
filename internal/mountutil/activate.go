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

// Package mountutil provides helpers for using a mount manager.
package mountutil

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"time"

	"github.com/containerd/errdefs"
	"github.com/containerd/log"

	"github.com/containerd/containerd/v2/core/mount"
)

// ActivateTemp activates mounts with mm for temporary use, so that mounts
// only a mount handler can mount (e.g., EROFS layers) or that use mount
// templates are mounted, and returns the system mounts that remain to be
// mounted, together with a function that deactivates them again.
//
// mounts are returned unchanged with mm nil, or when mm handles none of them.
// The returned mounts are meant to be mounted by the caller, e.g., with
// mount.WithTempMount or mount.WithReadonlyTempMount.
func ActivateTemp(ctx context.Context, mm mount.Manager, prefix string, mounts []mount.Mount) ([]mount.Mount, func(), error) {
	noop := func() {}
	if mm == nil || len(mounts) == 0 {
		return mounts, noop, nil
	}
	var b [3]byte
	// Ignore read failures, just decreases uniqueness
	rand.Read(b[:])
	id := fmt.Sprintf("%s-%d-%s", prefix, time.Now().UnixNano(), base64.URLEncoding.EncodeToString(b[:]))
	// Not activated with mount.WithTemporary: that has the mount manager mount
	// the system mounts too, so an overlay would be mounted with its upperdir
	// while the snapshot may be in use, instead of being left to the caller
	// to mount, e.g., read-only.
	info, err := mm.Activate(ctx, id, mounts)
	if err != nil {
		if errdefs.IsNotImplemented(err) {
			return mounts, noop, nil
		}
		return nil, noop, fmt.Errorf("failed to activate mounts: %w", err)
	}
	deactivate := func() {
		if err := mm.Deactivate(context.WithoutCancel(ctx), id); err != nil {
			log.G(ctx).WithError(err).WithField("name", id).Warn("failed to deactivate mounts")
		}
	}
	system := info.System
	if len(system) == 0 {
		// Every mount was handled: the last one is the filesystem root.
		if len(info.Active) == 0 {
			deactivate()
			return nil, noop, fmt.Errorf("activation of %d mounts returned no mounts: %w", len(mounts), errdefs.ErrUnknown)
		}
		system = []mount.Mount{{
			Type:    "bind",
			Source:  info.Active[len(info.Active)-1].MountPoint,
			Options: []string{"rbind"},
		}}
	}
	return system, deactivate, nil
}
