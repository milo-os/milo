package migration

import (
	"bytes"
	"context"
	"testing"
	"time"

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
	layout, err := NewEtcdLayout("/datum-core")
	require.NoError(t, err)
	stores := EtcdToCockroachDB{Etcd: c, Layout: layout}
	id, err := EtcdIdentity(ctx, c, layout)
	require.NoError(t, err)
	ids := StorageIDs{Source: id}
	message, err := stores.Finish(ctx, ids)
	require.NoError(t, err)
	require.Empty(t, message)

	require.NoError(t, writeMarker(ctx, c, etcdMarker{Floor: 10, MirrorRevision: 20}))
	_, err = stores.Finish(ctx, StorageIDs{Source: "etcd:0000000000000001/datum-core/"})
	require.ErrorIs(t, err, errNeedsOperator, "another etcd")
	other, err := NewEtcdLayout("/registry")
	require.NoError(t, err)
	_, err = EtcdToCockroachDB{Etcd: c, Layout: other}.Finish(ctx, ids)
	require.ErrorIs(t, err, errNeedsOperator, "another prefix")
	message, err = stores.Finish(ctx, ids)
	require.NoError(t, err)
	require.Contains(t, message, "removed the marker")
	_, ok, err := readMarker(ctx, c)
	require.NoError(t, err)
	require.False(t, ok)
}

// A reset that can't reach CockroachDB fails for a retry, not for an operator.
func TestResetRetriesAnUnreachableDatabase(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	err := EtcdToCockroachDB{DSN: "postgresql://root@127.0.0.1:1/milo?sslmode=disable&connect_timeout=2"}.Reset(ctx, StorageIDs{})
	require.Error(t, err)
	require.NotErrorIs(t, err, errNeedsOperator)
}
