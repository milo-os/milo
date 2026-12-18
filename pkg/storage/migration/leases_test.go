package migration

import (
	"bytes"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"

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

	leases, _, err := readEtcdLeases(ctx, c, layout)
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
	leases, _, err := readEtcdLeases(ctx, c, layout)
	require.NoError(t, err)
	require.NoError(t, checkLeases(source, leases, 0, 0))
}

// testLease is an encoded Lease with the duration in seconds, held when
// renewed isn't zero.
func testLease(t *testing.T, name string, seconds int32, renewed time.Time) cockroach.Object {
	t.Helper()
	lease := &coordinationv1.Lease{
		TypeMeta:   metav1.TypeMeta{APIVersion: "coordination.k8s.io/v1", Kind: "Lease"},
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: name},
		Spec:       coordinationv1.LeaseSpec{LeaseDurationSeconds: ptr.To(seconds)},
	}
	if !renewed.IsZero() {
		lease.Spec.HolderIdentity = ptr.To("holder")
		lease.Spec.RenewTime = &metav1.MicroTime{Time: renewed}
	}
	var value bytes.Buffer
	info, ok := runtime.SerializerInfoForMediaType(scheme.Codecs.SupportedMediaTypes(), runtime.ContentTypeProtobuf)
	require.True(t, ok)
	require.NoError(t, scheme.Codecs.EncoderForVersion(info.Serializer, coordinationv1.SchemeGroupVersion).Encode(lease, &value))
	return cockroach.Object{Key: "/leases/ns/" + name, Value: value.Bytes()}
}

// The handoff's deadline counts only Leases someone held, within their
// duration, when the Leases were read, Leases that don't decode count not at
// all, and longer Leases don't stretch it past a third of the default.
func TestHandoffBudget(t *testing.T) {
	read := time.Now()
	require.Equal(t, 5*time.Second, handoffBudget(nil, read), "a third of the default duration")
	require.Equal(t, 5*time.Second, handoffBudget([]cockroach.Object{
		testLease(t, "held", 60, read.Add(-time.Second)),
		testLease(t, "free", 3, time.Time{}),
		testLease(t, "expired", 6, read.Add(-time.Minute)),
		{Key: "/leases/ns/garbled", Value: []byte("not a Lease")},
	}, read))
	require.Equal(t, 4*time.Second, handoffBudget([]cockroach.Object{
		testLease(t, "held", 60, read), testLease(t, "short", 12, read.Add(-11*time.Second)),
	}, read), "held at the read, though its time is up by the time the deadline is set")
}

// The Lease changes since a revision are the Leases written and deleted after
// it, each as it is now, and leave out every other key.
func TestEtcdLeaseChanges(t *testing.T) {
	ctx := t.Context()
	c := testEtcd(t)
	layout, err := NewEtcdLayout("/datum-core")
	require.NoError(t, err)
	put := func(key, value string) {
		_, err := c.Put(ctx, key, value)
		require.NoError(t, err)
	}
	put("/datum-core/leases/ns/renewed", "1")
	put("/datum-core/leases/ns/deleted", "d")
	put("/projects/p/leases/ns/kept", "k")
	leases, rev, err := readEtcdLeases(ctx, c, layout)
	require.NoError(t, err)
	require.Len(t, leases, 3)

	put("/datum-core/leases/ns/renewed", "2")
	put("/datum-core/leases/ns/renewed", "3")
	_, err = c.Delete(ctx, "/datum-core/leases/ns/deleted")
	require.NoError(t, err)
	put("/projects/p/leases/ns/created", "c")
	put("/projects/p/configmaps/ns/other", "o")
	put("/datum-core/peerserverleases/a", "p")
	put("/registry/leases/ns/elsewhere", "e")

	changes, err := etcdLeaseChanges(ctx, c, layout, rev)
	require.NoError(t, err)
	require.Equal(t, map[objectID][]byte{
		{"", "/leases/ns/renewed"}:  []byte("3"),
		{"", "/leases/ns/deleted"}:  nil,
		{"p", "/leases/ns/created"}: []byte("c"),
	}, changes)

	all, puts, deletes := applyLeaseChanges(leases, changes)
	require.Len(t, all, 3)
	require.Len(t, puts, 2)
	require.Equal(t, []cockroach.Object{{Key: "/leases/ns/deleted"}}, deletes)

	none, err := etcdLeaseChanges(ctx, c, layout, rev+100)
	require.NoError(t, err)
	require.Empty(t, none)
}

// Once etcd compacted past the revision, the changes since are gone.
func TestEtcdLeaseChangesAfterACompaction(t *testing.T) {
	ctx := t.Context()
	c := testEtcd(t)
	layout, err := NewEtcdLayout("/datum-core")
	require.NoError(t, err)
	_, err = c.Put(ctx, "/datum-core/leases/ns/a", "1")
	require.NoError(t, err)
	_, rev, err := readEtcdLeases(ctx, c, layout)
	require.NoError(t, err)
	resp, err := c.Put(ctx, "/datum-core/leases/ns/a", "2")
	require.NoError(t, err)
	_, err = c.Put(ctx, "/datum-core/leases/ns/a", "3")
	require.NoError(t, err)
	_, err = c.Compact(ctx, resp.Header.Revision+1)
	require.NoError(t, err)
	_, err = etcdLeaseChanges(ctx, c, layout, rev)
	require.ErrorIs(t, err, errCutGone)
}

// A sync of changes into etcd writes how the Leases differ from the cut's,
// and nothing else.
func TestSyncLeaseChangesToEtcd(t *testing.T) {
	ctx := t.Context()
	c := testEtcd(t)
	layout, err := NewEtcdLayout("/datum-core")
	require.NoError(t, err)
	cut := []cockroach.Object{
		{Key: "/leases/ns/kept", Value: []byte("same")},
		{Key: "/leases/ns/renewed", Value: []byte("old")},
		{Project: "p", Key: "/leases/ns/deleted", Value: []byte("d")},
	}
	require.NoError(t, syncLeasesToEtcd(ctx, c, layout, cut))
	before, err := c.Get(ctx, "/datum-core/leases/ns/kept")
	require.NoError(t, err)

	now := []cockroach.Object{
		{Key: "/leases/ns/kept", Value: []byte("same")},
		{Key: "/leases/ns/renewed", Value: []byte("new")},
		{Project: "p", Key: "/leases/ns/created", Value: []byte("c")},
	}
	require.NoError(t, syncLeaseChangesToEtcd(ctx, c, layout, LeaseCut{leases: cut}, now))
	leases, _, err := readEtcdLeases(ctx, c, layout)
	require.NoError(t, err)
	require.NoError(t, checkLeases(now, leases, 0, 0))
	after, err := c.Get(ctx, "/datum-core/leases/ns/kept")
	require.NoError(t, err)
	require.Equal(t, before.Kvs[0].ModRevision, after.Kvs[0].ModRevision, "an unchanged Lease isn't written")
}
