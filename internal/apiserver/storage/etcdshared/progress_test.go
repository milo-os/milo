package etcdshared

import (
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.etcd.io/etcd/client/v3/kubernetes"
	"k8s.io/apimachinery/pkg/api/apitesting"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/apiserver/pkg/apis/example"
	examplev1 "k8s.io/apiserver/pkg/apis/example/v1"
	"k8s.io/apiserver/pkg/storage"
	"k8s.io/apiserver/pkg/storage/etcd3/testserver"
	"k8s.io/apiserver/pkg/storage/storagebackend"
)

// A store's watch of a quiet resource learns etcd's revision from a progress
// request, as the watch cache on it does, while other resources take writes.
func TestRequestProgressReachesEveryStoresWatches(t *testing.T) {
	c := testserver.RunEtcd(t, nil)
	orig := newSharedETCDClient
	newSharedETCDClient = func(storagebackend.TransportConfig) (*kubernetes.Client, error) { return c, nil }
	t.Cleanup(func() {
		newSharedETCDClient = orig
		clientsMu.Lock()
		clients = map[string]*runningClient{}
		clientsMu.Unlock()
	})

	scheme := runtime.NewScheme()
	metav1.AddToGroupVersion(scheme, metav1.SchemeGroupVersion)
	utilruntime.Must(example.AddToScheme(scheme))
	utilruntime.Must(examplev1.AddToScheme(scheme))
	codec := apitesting.TestCodec(serializer.NewCodecFactory(scheme), examplev1.SchemeGroupVersion)
	newStore := func(prefix string) storage.Interface {
		cfg := storagebackend.ConfigForResource{
			Config: storagebackend.Config{
				Transport: mkTransport("embedded"),
				Prefix:    prefix,
				Codec:     codec,
			},
			GroupResource: schema.GroupResource{Resource: "pods"},
		}
		s, destroy, err := newRawStorage(cfg, func() runtime.Object { return &example.Pod{} },
			func() runtime.Object { return &example.PodList{} }, "/pods")
		require.NoError(t, err)
		t.Cleanup(destroy)
		return s
	}
	quiet, busy := newStore("/quiet"), newStore("/busy")

	ctx := t.Context()
	rev, err := quiet.GetCurrentResourceVersion(ctx)
	require.NoError(t, err)
	w, err := quiet.Watch(ctx, "/pods/", storage.ListOptions{
		ResourceVersion: strconv.FormatUint(rev, 10),
		Recursive:       true,
		ProgressNotify:  true,
		Predicate:       storage.SelectionPredicate{AllowWatchBookmarks: true},
	})
	require.NoError(t, err)
	t.Cleanup(w.Stop)

	var last uint64
	for _, name := range []string{"a", "b", "c"} {
		out := &example.Pod{}
		require.NoError(t, busy.Create(ctx, "/pods/ns/"+name, &example.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns"}}, out, 0))
		last, err = storage.APIObjectVersioner{}.ObjectResourceVersion(out)
		require.NoError(t, err)
	}

	require.NoError(t, RequestProgress(ctx))
	select {
	case ev := <-w.ResultChan():
		require.Equal(t, watch.Bookmark, ev.Type, "%+v", ev)
		got, err := storage.APIObjectVersioner{}.ObjectResourceVersion(ev.Object)
		require.NoError(t, err)
		require.GreaterOrEqual(t, got, last)
	case <-time.After(10 * time.Second):
		t.Fatal("the quiet store's watch got no progress")
	}
}
