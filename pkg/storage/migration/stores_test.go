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

// A move back's Reset removes only its own marker from etcd.
func TestResetRemovesOnlyItsOwnMarker(t *testing.T) {
	ctx := t.Context()
	c := testEtcd(t)
	layout, err := NewEtcdLayout("/datum-core")
	require.NoError(t, err)
	id, err := EtcdIdentity(ctx, c, layout)
	require.NoError(t, err)
	ids := StorageIDs{Source: "cockroachdb:1", Destination: id}
	stores := CockroachDBToEtcd{Etcd: c, Layout: layout}.Bind(ids, "mine")

	require.NoError(t, writeMarker(ctx, c, etcdMarker{Floor: 10, MirrorRevision: 20, By: "other"}))
	require.ErrorIs(t, stores.Reset(ctx, ids), errNeedsOperator)
	_, ok, err := readMarker(ctx, c)
	require.NoError(t, err)
	require.True(t, ok)

	require.NoError(t, writeMarker(ctx, c, etcdMarker{Floor: 10, MirrorRevision: 20, By: "mine"}))
	require.NoError(t, stores.Reset(ctx, ids))
	_, ok, err = readMarker(ctx, c)
	require.NoError(t, err)
	require.False(t, ok)
	require.NoError(t, stores.Reset(ctx, ids), "nothing to remove")
}

// A move needs a licensed CockroachDB unless it rehearses, and goes on, saying
// so, when it can't tell.
func TestLicenseVerdict(t *testing.T) {
	for name, tc := range map[string]struct {
		licensed, known, allow bool
		says, refuses          string
	}{
		"licensed":             {licensed: true, known: true},
		"unlicensed":           {known: true, refuses: "CockroachDB has no license"},
		"rehearsing":           {known: true, allow: true, says: "; CockroachDB has no license"},
		"hidden from the user": {says: "can't tell whether CockroachDB has a license"},
	} {
		t.Run(name, func(t *testing.T) {
			says, err := licenseVerdict(tc.licensed, tc.known, tc.allow)
			if tc.refuses != "" {
				require.ErrorIs(t, err, errNeedsOperator)
				require.ErrorContains(t, err, tc.refuses)
				return
			}
			require.NoError(t, err)
			if tc.says == "" {
				require.Empty(t, says)
			} else {
				require.Contains(t, says, tc.says)
			}
		})
	}
}
