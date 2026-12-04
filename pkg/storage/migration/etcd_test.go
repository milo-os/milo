package migration

import (
	"iter"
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

func read(objects iter.Seq2[cockroach.Object, error]) ([]cockroach.Object, error) {
	var out []cockroach.Object
	for o, err := range objects {
		if err != nil {
			return out, err
		}
		out = append(out, o)
	}
	return out, nil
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
	got, err := read(ReadEtcd(ctx, c, layout, rev))
	require.NoError(t, err)
	require.Equal(t, []cockroach.Object{
		{Key: "/namespaces/default", Revision: shared, Value: []byte("ns")},
		{Project: "p1", Key: "/pods/ns/a", Revision: project, Value: []byte("pod")},
	}, got)

	put("/projects/p1/events/ns/e", "event", clientv3.WithLease(lease.ID))
	rev, err = EtcdRevision(ctx, c)
	require.NoError(t, err)
	_, err = read(ReadEtcd(ctx, c, layout, rev))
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
