package migration

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"
	etcd3testing "k8s.io/apiserver/pkg/storage/etcd3/testing"

	"go.miloapis.com/milo/pkg/storage/cockroach"
)

func testEtcd(t *testing.T) *clientv3.Client {
	t.Helper()
	server, _ := etcd3testing.NewUnsecuredEtcd3TestClientServer(t)
	return server.V3Client.Client
}

// ReadEtcd maps the shared prefix and each project's to the keys the
// CockroachDB storage uses, as of one revision, and leaves out other API
// servers' keys and the peer-endpoint leases.
func TestReadEtcd(t *testing.T) {
	ctx := t.Context()
	c := testEtcd(t)
	put := func(key, value string, opts ...clientv3.OpOption) int64 {
		t.Helper()
		resp, err := c.Put(ctx, key, value, opts...)
		require.NoError(t, err)
		return resp.Header.Revision
	}
	lease, err := c.Grant(ctx, 60)
	require.NoError(t, err)

	shared := put("/datum-core/namespaces/default", "ns")
	put("/registry/activity.miloapis.com/x", "other")
	put("/datum-core/peerserverleases/server-1", "lease", clientv3.WithLease(lease.ID))
	project := put("/projects/p1/pods/ns/a", "pod")
	rev, err := EtcdRevision(ctx, c)
	require.NoError(t, err)
	put("/projects/p1/pods/ns/b", "later")

	layout, err := NewEtcdLayout("/datum-core")
	require.NoError(t, err)
	got, err := collect(ReadEtcd(ctx, c, layout, rev))
	require.NoError(t, err)
	require.Equal(t, []cockroach.Object{
		{Key: "/namespaces/default", Revision: shared, Value: []byte("ns")},
		{Project: "p1", Key: "/pods/ns/a", Revision: project, Value: []byte("pod")},
	}, got)

	put("/projects/p1/events/ns/e", "event", clientv3.WithLease(lease.ID))
	rev, err = EtcdRevision(ctx, c)
	require.NoError(t, err)
	_, err = collect(ReadEtcd(ctx, c, layout, rev))
	require.ErrorContains(t, err, "attached to lease")
}

func TestEtcdLayoutRejectsKeysWithoutAnObject(t *testing.T) {
	layout, err := NewEtcdLayout("datum-core/")
	require.NoError(t, err)
	for _, key := range []string{"/projects/p1", "/projects/p1/", "/projects//pods/a", "/datum-core/"} {
		_, err := layout.object(&mvccpb.KeyValue{Key: []byte(key)})
		require.Error(t, err, key)
	}
	for _, prefix := range []string{"/", "/projects", "/projects/p1"} {
		_, err := NewEtcdLayout(prefix)
		require.Error(t, err, prefix)
	}
}

// etcdChangesSince finds Milo's keys written or deleted after a revision, and
// leaves out Leases, which keep changing, and other API servers' keys.
func TestEtcdChangesSinceCopy(t *testing.T) {
	ctx := t.Context()
	c := testEtcd(t)
	put := func(key string) {
		t.Helper()
		_, err := c.Put(ctx, key, "v")
		require.NoError(t, err)
	}
	put("/datum-core/namespaces/default")
	put("/projects/p1/pods/ns/a")
	put("/projects/p1/pods/ns/b")
	put("/projects/p1/leases/ns/l")
	rev, err := EtcdRevision(ctx, c)
	require.NoError(t, err)
	layout, err := NewEtcdLayout("/datum-core")
	require.NoError(t, err)
	// The copy holds what etcd held at rev, with etcd's revisions.
	copied, err := collect(ReadEtcd(ctx, c, layout, rev))
	require.NoError(t, err)

	changed, err := etcdChangesSinceCopy(ctx, c, layout, values(copied))
	require.NoError(t, err)
	require.Empty(t, changed)

	put("/projects/p1/leases/ns/l")
	put("/projects/p1/leases/ns/new")
	put("/registry/activity.miloapis.com/x")
	put("/projects/p1/pods/ns/a")
	put("/datum-core/configmaps/ns/new")
	_, err = c.Delete(ctx, "/projects/p1/pods/ns/b")
	require.NoError(t, err)
	// History the check doesn't need.
	now, err := EtcdRevision(ctx, c)
	require.NoError(t, err)
	_, err = c.Compact(ctx, now)
	require.NoError(t, err)
	changed, err = etcdChangesSinceCopy(ctx, c, layout, values(copied))
	require.NoError(t, err)
	require.Equal(t, []string{"/datum-core/configmaps/ns/new", "/projects/p1/pods/ns/a", "/projects/p1/pods/ns/b"}, changed)
}
