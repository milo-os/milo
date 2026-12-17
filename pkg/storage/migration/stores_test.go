package migration

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"

	"go.miloapis.com/milo/pkg/storage/cockroach"
)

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
		_, err := collect(largest.track(layout, objects(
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
