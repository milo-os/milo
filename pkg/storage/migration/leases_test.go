package migration

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"go.miloapis.com/milo/pkg/storage/cockroach"
)

// The changes are the Leases that are new or changed, and the ones gone.
func TestLeaseChanges(t *testing.T) {
	kept := cockroach.Object{Key: "/leases/ns/kept", Value: []byte("same")}
	puts, deletes := leaseChanges(
		[]cockroach.Object{kept, {Key: "/leases/ns/renewed", Value: []byte("new")}, {Project: "p", Key: "/leases/ns/created", Value: []byte("c")}},
		[]cockroach.Object{kept, {Key: "/leases/ns/renewed", Value: []byte("old")}, {Project: "p", Key: "/leases/ns/deleted", Value: []byte("d")}},
	)
	require.Equal(t, []cockroach.Object{{Key: "/leases/ns/renewed", Value: []byte("new")}, {Project: "p", Key: "/leases/ns/created", Value: []byte("c")}}, puts)
	require.Equal(t, []cockroach.Object{{Project: "p", Key: "/leases/ns/deleted", Value: []byte("d")}}, deletes)
}

// A sync into etcd creates, updates and deletes Leases until etcd holds the
// source's, and leaves every other key alone.
func TestSyncLeasesToEtcd(t *testing.T) {
	ctx := t.Context()
	c := testEtcd(t)
	layout, err := NewEtcdLayout("/datum-core")
	require.NoError(t, err)
	for key, value := range map[string]string{
		"/datum-core/leases/ns/renewed":   "old",
		"/datum-core/leases/ns/kept":      "same",
		"/projects/p/leases/ns/deleted":   "d",
		"/datum-core/configmaps/ns/other": "o",
	} {
		_, err := c.Put(ctx, key, value)
		require.NoError(t, err)
	}
	source := []cockroach.Object{
		{Key: "/leases/ns/kept", Value: []byte("same")},
		{Key: "/leases/ns/renewed", Value: []byte("new")},
		{Project: "p", Key: "/leases/ns/created", Value: []byte("c")},
	}
	require.NoError(t, syncLeasesToEtcd(ctx, c, layout, source))

	leases, err := readEtcdLeases(ctx, c, layout)
	require.NoError(t, err)
	require.NoError(t, checkLeases(source, leases, 0, 0))
	resp, err := c.Get(ctx, "/datum-core/configmaps/ns/other")
	require.NoError(t, err)
	require.Len(t, resp.Kvs, 1)
}

// A sync into etcd of more Lease bytes than one etcd request takes writes
// them in several.
func TestSyncLeasesToEtcdSplitsLargeChanges(t *testing.T) {
	ctx := t.Context()
	c := testEtcd(t)
	layout, err := NewEtcdLayout("/datum-core")
	require.NoError(t, err)
	var source []cockroach.Object
	for i := range 100 {
		source = append(source, cockroach.Object{Key: fmt.Sprintf("/leases/ns/l%d", i), Value: bytes.Repeat([]byte("v"), 20<<10)})
	}
	require.NoError(t, syncLeasesToEtcd(ctx, c, layout, source))
	leases, err := readEtcdLeases(ctx, c, layout)
	require.NoError(t, err)
	require.NoError(t, checkLeases(source, leases, 0, 0))
}
