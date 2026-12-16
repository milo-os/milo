package etcdshared

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	clientv3 "go.etcd.io/etcd/client/v3"
	"go.etcd.io/etcd/client/v3/kubernetes"
	"k8s.io/apiserver/pkg/storage/etcd3/testserver"
	"k8s.io/apiserver/pkg/storage/storagebackend"
)

// A watch of a quiet key learns etcd's revision from a progress request,
// as a watch cache of a quiet resource does.
func TestRequestProgressReachesQuietWatches(t *testing.T) {
	c := testserver.RunEtcd(t, nil)
	orig := newSharedETCDClient
	newSharedETCDClient = func(storagebackend.TransportConfig) (*kubernetes.Client, error) { return c, nil }
	t.Cleanup(func() {
		newSharedETCDClient = orig
		clientsMu.Lock()
		clients = map[string]*runningClient{}
		clientsMu.Unlock()
	})
	client, release, err := acquireClient(mkTransport("embedded"))
	require.NoError(t, err)
	t.Cleanup(release)

	ctx := t.Context()
	quiet := client.Watch(clientv3.WithRequireLeader(ctx), "/quiet/", clientv3.WithPrefix(), clientv3.WithCreatedNotify())
	require.True(t, (<-quiet).Created)
	var last int64
	for range 3 {
		resp, err := client.Put(ctx, "/busy/key", "v")
		require.NoError(t, err)
		last = resp.Header.Revision
	}

	require.NoError(t, RequestProgress(ctx))
	select {
	case resp := <-quiet:
		require.True(t, resp.IsProgressNotify(), "%+v", resp)
		require.GreaterOrEqual(t, resp.Header.Revision, last)
	case <-time.After(10 * time.Second):
		t.Fatal("the quiet watch got no progress notification")
	}
}
