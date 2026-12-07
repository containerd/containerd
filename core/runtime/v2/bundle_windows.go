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

package v2

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/containerd/log"

	"github.com/containerd/containerd/v2/internal/kmutex"
)

// bundleOwner is the latest create of a bundle path in this process.
type bundleOwner struct {
	gen uint64
	// leftover is set if the Delete of that bundle failed.
	leftover bool
}

var (
	// bundleOwners holds a bundleOwner for each bundle path that is live or
	// whose Delete failed.
	bundleOwners sync.Map
	// bundleGen generates the gen of new bundles.
	bundleGen atomic.Uint64
	// bundleLocks serializes create and delete of the same bundle path.
	bundleLocks = kmutex.New()
)

// key is the owner and lock key of the bundle. Windows paths ignore case, so
// IDs that differ only in case share one directory.
func (b *Bundle) key() string {
	p, err := filepath.Abs(b.Path)
	if err != nil {
		p = b.Path
	}
	return strings.ToLower(p)
}

// replaced reports whether a newer create took over the path of the bundle.
func (b *Bundle) replaced() bool {
	o, ok := bundleOwners.Load(b.key())
	return ok && o.(bundleOwner).gen != b.gen
}

// adoptTracked takes the gen tracked for the path, so that a bundle created in
// this process can be deleted through the loaded handle.
func (b *Bundle) adoptTracked(ctx context.Context) error {
	if err := bundleLocks.Lock(ctx, b.key()); err != nil {
		return err
	}
	defer bundleLocks.Unlock(b.key())
	if o, ok := bundleOwners.Load(b.key()); ok {
		b.gen = o.(bundleOwner).gen
	}
	return nil
}

// mkdir creates the bundle directory and takes a new gen for the bundle. A shim
// that is still exiting holds files in the bundle, so an existing directory is
// replaced if its own Delete failed. Any other belongs to a task that is live
// or still being created, so a second create for the same ID fails with "file
// exists" and leaves it alone.
func (b *Bundle) mkdir(ctx context.Context) error {
	if err := bundleLocks.Lock(ctx, b.key()); err != nil {
		return err
	}
	defer bundleLocks.Unlock(b.key())
	o, _ := bundleOwners.Load(b.key())
	if err := mkdirReplace(ctx, b.Path, 0700, o != nil && o.(bundleOwner).leftover); err != nil {
		return err
	}
	b.gen = bundleGen.Add(1)
	bundleOwners.Store(b.key(), bundleOwner{gen: b.gen})
	return nil
}

// forget drops the tracking of a bundle whose create failed.
func (b *Bundle) forget() {
	if b.gen != 0 {
		bundleOwners.CompareAndDelete(b.key(), bundleOwner{gen: b.gen})
	}
}

// deleteTracked runs del unless a newer create replaced the bundle, and records
// whether it left the bundle behind.
func (b *Bundle) deleteTracked(del func() error) error {
	// Held through the owner update, so a create never sees it stale.
	// Cannot fail without a cancelable context.
	bundleLocks.Lock(context.Background(), b.key())
	defer bundleLocks.Unlock(b.key())
	if b.replaced() {
		// A newer create replaced this bundle, so the path is not ours.
		log.L.WithField("bundle", b.Path).Warn("not deleting bundle replaced by a newer create")
		return nil
	}
	err := del()
	if err != nil {
		bundleOwners.Store(b.key(), bundleOwner{gen: b.gen, leftover: true})
	} else {
		bundleOwners.Delete(b.key())
	}
	return err
}
