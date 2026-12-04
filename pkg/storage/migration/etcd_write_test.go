package migration

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	clientv3 "go.etcd.io/etcd/client/v3"

	"go.miloapis.com/milo/pkg/storage/cockroach"
)

// The raise moves etcd's revision to the target and compacts as it goes, so
// the versions it writes don't pile up.
func TestRaiseEtcdRevision(t *testing.T) {
	ctx := t.Context()
	c := testEtcd(t)
	start, err := EtcdRevision(ctx, c)
	require.NoError(t, err)

	require.NoError(t, RaiseEtcdRevision(ctx, c, start+1000, RaiseOptions{Workers: 8, CompactEvery: 200}))
	rev, err := EtcdRevision(ctx, c)
	require.NoError(t, err)
	require.GreaterOrEqual(t, rev, start+1000)
	_, err = c.Get(ctx, revisionKey, clientv3.WithRev(start+1))
	require.ErrorIs(t, err, rpctypes.ErrCompacted)

	require.NoError(t, RaiseEtcdRevision(ctx, c, start+10, RaiseOptions{Workers: 8}), "a revision already past the target")
	after, err := EtcdRevision(ctx, c)
	require.NoError(t, err)
	require.Equal(t, rev, after)
}

// The mirror leaves etcd holding exactly the objects under the layout, each
// at a new revision, and leaves other API servers' keys and the peer-endpoint
// leases alone.
func TestMirrorToEtcd(t *testing.T) {
	ctx := t.Context()
	c := testEtcd(t)
	put := func(key, value string) {
		t.Helper()
		_, err := c.Put(ctx, key, value)
		require.NoError(t, err)
	}
	put("/datum-core/namespaces/default", "old")
	put("/projects/p1/pods/ns/gone", "gone")
	put("/datum-core/peerserverleases/server-1", "lease")
	put("/registry/activity.miloapis.com/x", "other")
	before, err := EtcdRevision(ctx, c)
	require.NoError(t, err)

	layout, err := NewEtcdLayout("/datum-core")
	require.NoError(t, err)
	mirrored := []cockroach.Object{
		{Key: "/namespaces/default", Revision: 7, Value: []byte("new")},
		{Project: "p2", Key: "/pods/ns/a", Revision: 9, Value: []byte("pod")},
	}
	written, err := MirrorToEtcd(ctx, c, layout, objects(mirrored...))
	require.NoError(t, err)
	require.Equal(t, 2, written)

	rev, err := EtcdRevision(ctx, c)
	require.NoError(t, err)
	n, diffs, err := CompareValues(objects(mirrored...), ReadEtcd(ctx, c, layout, rev))
	require.NoError(t, err)
	require.Equal(t, 2, n)
	require.Empty(t, diffs)
	for o, err := range ReadEtcd(ctx, c, layout, rev) {
		require.NoError(t, err)
		require.Greater(t, o.Revision, before, o.Key)
	}
	for _, key := range []string{"/datum-core/peerserverleases/server-1", "/registry/activity.miloapis.com/x"} {
		resp, err := c.Get(ctx, key)
		require.NoError(t, err)
		require.Len(t, resp.Kvs, 1, key)
	}
}

// The mirror splits transactions by bytes as well as keys, so objects that
// add up to more than etcd's request limit still go in.
func TestMirrorToEtcdBatchesByBytes(t *testing.T) {
	ctx := t.Context()
	c := testEtcd(t)
	layout, err := NewEtcdLayout("/datum-core")
	require.NoError(t, err)
	var mirrored []cockroach.Object
	for i := range 100 {
		mirrored = append(mirrored, cockroach.Object{Key: fmt.Sprintf("/crds/%d", i), Revision: int64(i + 1), Value: bytes.Repeat([]byte("x"), 20<<10)})
	}
	written, err := MirrorToEtcd(ctx, c, layout, objects(mirrored...))
	require.NoError(t, err)
	require.Equal(t, 100, written)
}

// An object too large for one etcd request fails the check, and one that
// just fits passes it.
func TestLargestObject(t *testing.T) {
	layout, err := NewEtcdLayout("/datum-core")
	require.NoError(t, err)
	for _, tc := range []struct {
		size int
		fits bool
	}{{1 << 10, true}, {maxObjectBytes - 100, true}, {etcdMaxRequestBytes, false}} {
		var largest largestObject
		_, err := read(largest.track(layout, objects(
			cockroach.Object{Key: "/a", Value: []byte("small")},
			cockroach.Object{Key: "/big", Value: bytes.Repeat([]byte("x"), tc.size)},
		)))
		require.NoError(t, err)
		require.Equal(t, "/datum-core/big", largest.key)
		if tc.fits {
			require.NoError(t, largest.check())
		} else {
			require.ErrorIs(t, largest.check(), errNeedsOperator)
		}
	}
}

// A move to CockroachDB finishes by removing the marker an earlier move back
// left in etcd, which would stop the next move back.
func TestFinishRemovesAnEarlierMoveBacksMarker(t *testing.T) {
	ctx := t.Context()
	c := testEtcd(t)
	stores := EtcdToCockroachDB{Etcd: c}
	message, err := stores.Finish(ctx)
	require.NoError(t, err)
	require.Empty(t, message)

	require.NoError(t, writeMarker(ctx, c, etcdMarker{Floor: 10, MirrorRevision: 20}))
	message, err = stores.Finish(ctx)
	require.NoError(t, err)
	require.Contains(t, message, "removed the marker")
	_, ok, err := readMarker(ctx, c)
	require.NoError(t, err)
	require.False(t, ok)
}
