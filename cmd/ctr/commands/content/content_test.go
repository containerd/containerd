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
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/leases"
	"github.com/containerd/containerd/v2/core/metadata"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/plugins/content/local"
	"github.com/containerd/errdefs"
	digest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"
	bolt "go.etcd.io/bbolt"
)

func newTestStore(t *testing.T) (context.Context, *metadata.DB, content.Store, leases.Manager) {
	t.Helper()

	root := t.TempDir()
	localStore, err := local.NewStore(root)
	require.NoError(t, err)

	boltDB, err := bolt.Open(filepath.Join(root, "metadata.db"), 0o600, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, boltDB.Close())
	})

	ctx := namespaces.WithNamespace(context.Background(), "test-ns")
	mdb := metadata.NewDB(boltDB, localStore, nil)
	require.NoError(t, mdb.Init(ctx))

	return ctx, mdb, mdb.ContentStore(), metadata.NewLeaseManager(mdb)
}

type recordingLeaseManager struct {
	leases.Manager
	deleteCtxErr    error
	deleteHasDeadln bool
	deleteSync      bool
	deleteCalls     int
}

func (r *recordingLeaseManager) Delete(ctx context.Context, lease leases.Lease, opts ...leases.DeleteOpt) error {
	r.deleteCalls++
	r.deleteCtxErr = ctx.Err()
	_, r.deleteHasDeadln = ctx.Deadline()
	var deleteOpts leases.DeleteOptions
	for _, opt := range opts {
		if err := opt(ctx, &deleteOpts); err != nil {
			return err
		}
	}
	r.deleteSync = deleteOpts.Synchronous
	return r.Manager.Delete(ctx, lease, opts...)
}

type cancelOnRead struct {
	cancel context.CancelFunc
	err    error
}

func (c cancelOnRead) Read([]byte) (int, error) {
	c.cancel()
	return 0, c.err
}

func TestIngestLeaseDurationFlag(t *testing.T) {
	var found bool
	for _, flag := range ingestCommand.Flags {
		for _, name := range flag.Names() {
			if name != "lease-duration" {
				continue
			}
			durationFlag, ok := flag.(*cli.DurationFlag)
			require.True(t, ok, "lease-duration flag has type %T, want *cli.DurationFlag", flag)
			require.Equal(t, defaultIngestLeaseDuration, durationFlag.Value)
			found = true
		}
	}
	require.True(t, found, "lease-duration flag not found")

	err := ingestCommand.Run(context.Background(), []string{"ingest", "--lease-duration", "-1s", "test-ref"})
	require.ErrorContains(t, err, "invalid lease duration")
}

func TestIngestContentProtectsAgainstGC(t *testing.T) {
	ctx, mdb, cs, lm := newTestStore(t)
	payload := []byte("hello containerd")
	dgst := digest.FromBytes(payload)

	startedAt := time.Now()
	err := ingestContent(ctx, cs, lm, defaultIngestLeaseDuration, "ref-protected", bytes.NewReader(payload), ocispec.Descriptor{})
	finishedAt := time.Now()
	require.NoError(t, err)

	leaseList, err := lm.List(ctx)
	require.NoError(t, err)
	require.Len(t, leaseList, 1)

	expiresStr := leaseList[0].Labels["containerd.io/gc.expire"]
	expiresAt, err := time.Parse(time.RFC3339, expiresStr)
	require.NoError(t, err)
	// WithExpiration formats with RFC3339 (second precision), so allow 1s slack on each side.
	require.False(t, expiresAt.Before(startedAt.Add(defaultIngestLeaseDuration-time.Second)), "expiration %s before lower bound", expiresAt)
	require.False(t, expiresAt.After(finishedAt.Add(defaultIngestLeaseDuration+time.Second)), "expiration %s after upper bound", expiresAt)

	_, err = mdb.GarbageCollect(ctx)
	require.NoError(t, err)

	_, err = cs.Info(ctx, dgst)
	require.NoError(t, err, "ingested content should survive GC while temporary lease is active")

	require.NoError(t, lm.Delete(ctx, leaseList[0], leases.SynchronousDelete))
	_, err = mdb.GarbageCollect(ctx)
	require.NoError(t, err)

	_, err = cs.Info(ctx, dgst)
	require.True(t, errdefs.IsNotFound(err), "expected not found after lease deletion and GC, got %v", err)
}

func TestIngestContentDurableLabelSurvivesLeaseDeletion(t *testing.T) {
	ctx, mdb, cs, lm := newTestStore(t)
	payload := []byte("durable content")
	dgst := digest.FromBytes(payload)

	err := ingestContent(ctx, cs, lm, defaultIngestLeaseDuration, "ref-durable", bytes.NewReader(payload), ocispec.Descriptor{})
	require.NoError(t, err)

	_, err = cs.Update(ctx, content.Info{
		Digest: dgst,
		Labels: map[string]string{
			"containerd.io/gc.root": "true",
		},
	}, "labels.containerd.io/gc.root")
	require.NoError(t, err)

	leaseList, err := lm.List(ctx)
	require.NoError(t, err)
	require.Len(t, leaseList, 1)

	require.NoError(t, lm.Delete(ctx, leaseList[0], leases.SynchronousDelete))
	_, err = mdb.GarbageCollect(ctx)
	require.NoError(t, err)

	_, err = cs.Info(ctx, dgst)
	require.NoError(t, err, "content with durable gc.root label should survive temporary lease deletion")
}

func TestIngestContentAlreadyExistsAttachesLease(t *testing.T) {
	ctx, mdb, cs, lm := newTestStore(t)
	payload := []byte("existing content")
	dgst := digest.FromBytes(payload)
	desc := ocispec.Descriptor{Digest: dgst, Size: int64(len(payload))}

	require.NoError(t, content.WriteBlob(ctx, cs, "ref-initial", bytes.NewReader(payload), desc))

	require.NoError(t, ingestContent(ctx, cs, lm, defaultIngestLeaseDuration, "ref-duplicate", bytes.NewReader(payload), desc))

	leaseList, err := lm.List(ctx)
	require.NoError(t, err)
	require.Len(t, leaseList, 1)

	_, err = mdb.GarbageCollect(ctx)
	require.NoError(t, err)

	_, err = cs.Info(ctx, dgst)
	require.NoError(t, err, "existing content should survive GC under the temporary lease")
}

func TestIngestContentZeroLeaseDuration(t *testing.T) {
	ctx, mdb, cs, lm := newTestStore(t)
	payload := []byte("unleased content")
	dgst := digest.FromBytes(payload)

	err := ingestContent(ctx, cs, lm, 0, "ref-unleased", bytes.NewReader(payload), ocispec.Descriptor{})
	require.NoError(t, err)

	leaseList, err := lm.List(ctx)
	require.NoError(t, err)
	require.Empty(t, leaseList)

	_, err = mdb.GarbageCollect(ctx)
	require.NoError(t, err)

	_, err = cs.Info(ctx, dgst)
	require.True(t, errdefs.IsNotFound(err), "expected not found without lease after GC, got %v", err)
}

func TestIngestContentNegativeLeaseDuration(t *testing.T) {
	ctx, _, cs, lm := newTestStore(t)

	err := ingestContent(ctx, cs, lm, -time.Second, "ref-negative", bytes.NewReader([]byte("data")), ocispec.Descriptor{})
	require.ErrorContains(t, err, "invalid lease duration")

	leaseList, err := lm.List(ctx)
	require.NoError(t, err)
	require.Empty(t, leaseList)
}

func TestIngestContentFailureDeletesLease(t *testing.T) {
	t.Run("digest mismatch", func(t *testing.T) {
		ctx, _, cs, lm := newTestStore(t)
		spy := &recordingLeaseManager{Manager: lm}

		payload := []byte("bad digest payload")
		wrongDigest := digest.FromBytes([]byte("other payload"))
		err := ingestContent(ctx, cs, spy, defaultIngestLeaseDuration, "ref-mismatch", bytes.NewReader(payload), ocispec.Descriptor{Digest: wrongDigest})
		require.Error(t, err)

		require.Equal(t, 1, spy.deleteCalls)
		require.True(t, spy.deleteSync)
		require.NoError(t, spy.deleteCtxErr)
		require.True(t, spy.deleteHasDeadln)

		leaseList, err := lm.List(ctx)
		require.NoError(t, err)
		require.Empty(t, leaseList)
	})

	t.Run("context canceled during write", func(t *testing.T) {
		baseCtx, _, cs, lm := newTestStore(t)
		ctx, cancel := context.WithCancel(baseCtx)
		spy := &recordingLeaseManager{Manager: lm}

		err := ingestContent(ctx, cs, spy, defaultIngestLeaseDuration, "ref-canceled", cancelOnRead{
			cancel: cancel,
			err:    errors.Join(context.Canceled, errors.New("read aborted")),
		}, ocispec.Descriptor{})
		require.ErrorIs(t, err, context.Canceled)

		require.Equal(t, 1, spy.deleteCalls)
		require.True(t, spy.deleteSync)
		require.NoError(t, spy.deleteCtxErr, "lease cleanup context must not be canceled")
		require.True(t, spy.deleteHasDeadln, "lease cleanup context should have a deadline")

		leaseList, err := lm.List(baseCtx)
		require.NoError(t, err)
		require.Empty(t, leaseList)
	})
}
