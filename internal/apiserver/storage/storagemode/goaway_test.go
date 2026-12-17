package storagemode

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/sets"
	genericapifilters "k8s.io/apiserver/pkg/endpoints/filters"
	"k8s.io/apiserver/pkg/endpoints/request"

	infrav1alpha1 "go.miloapis.com/milo/pkg/apis/infrastructure/v1alpha1"
)

// A rejected write to a Lease closes its HTTP/2 connection, so the client's
// next request opens a new one. Other requests keep the connection.
func TestGoawayWhileLeasesMoved(t *testing.T) {
	guard := &Guard{}
	resolver := &request.RequestInfoFactory{APIPrefixes: sets.NewString("api", "apis"), GrouplessAPIPrefixes: sets.NewString("api")}
	h := genericapifilters.WithRequestInfo(WithGoawayWhileLeasesMoved(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}), guard), resolver)
	srv := httptest.NewUnstartedServer(h)
	srv.EnableHTTP2 = true
	var conns atomic.Int32
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			conns.Add(1)
		}
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	c := srv.Client()

	send := func(method, path string) {
		t.Helper()
		req, err := http.NewRequest(method, srv.URL+path, strings.NewReader("{}"))
		require.NoError(t, err)
		resp, err := c.Do(req)
		require.NoError(t, err)
		require.Equal(t, 2, resp.ProtoMajor)
		require.NoError(t, resp.Body.Close())
	}
	lease := "/apis/coordination.k8s.io/v1/namespaces/default/leases/l"

	guard.SetMode(infrav1alpha1.StorageModeReadOnlyExceptLeases)
	send(http.MethodPut, lease)
	send(http.MethodGet, lease)
	send(http.MethodPost, "/api/v1/namespaces/default/configmaps")
	require.Equal(t, int32(1), conns.Load(), "requests the guard doesn't reject as Lease writes keep the connection")

	guard.SetMode(infrav1alpha1.StorageModeReadOnly)
	send(http.MethodGet, lease)
	require.Equal(t, int32(1), conns.Load())
	send(http.MethodPut, lease)
	send(http.MethodGet, lease)
	require.Equal(t, int32(2), conns.Load(), "the request after a rejected Lease write opens a new connection")
}
