package storagemode

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// A rejected Lease write, shared or in a project, loses its Retry-After, so
// client-go returns it at once. Other rejected requests keep theirs, so
// client-go still retries them.
func TestWithoutLeaseRetryAfter(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		status := kinds[leases].rejection.(*apierrors.StatusError).Status()
		status.TypeMeta = metav1.TypeMeta{Kind: "Status", APIVersion: "v1"}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusTooManyRequests)
		_ = json.NewEncoder(w).Encode(status)
	}))
	t.Cleanup(srv.Close)
	const project = "/apis/resourcemanager.miloapis.com/v1alpha1/projects/p1/control-plane"
	const lease = "/apis/coordination.k8s.io/v1/namespaces/kube-system/leases/apiserver-a"

	rt := WithoutLeaseRetryAfter(http.DefaultTransport)
	for _, c := range []struct {
		method, path string
		retried      bool
	}{
		{http.MethodPut, lease, false},
		{http.MethodDelete, project + lease, false},
		{http.MethodPost, "/apis/coordination.k8s.io/v1/namespaces/kube-system/leases", false},
		{http.MethodGet, lease, true},
		{http.MethodPut, lease + "/status", true},
		{http.MethodPut, "/api/v1/namespaces/default/configmaps/c", true},
	} {
		req, err := http.NewRequest(c.method, srv.URL+c.path, nil)
		require.NoError(t, err)
		resp, err := rt.RoundTrip(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, c.retried, resp.Header.Get("Retry-After") != "", "%s %s", c.method, c.path)
	}

	requests.Store(0)
	cfg := &rest.Config{Host: srv.URL + project}
	cfg.Wrap(WithoutLeaseRetryAfter)
	_, err := kubernetes.NewForConfigOrDie(cfg).CoordinationV1().Leases("kube-system").
		Update(t.Context(), &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Name: "apiserver-a"}}, metav1.UpdateOptions{})
	require.True(t, apierrors.IsTooManyRequests(err), "got %v", err)
	require.EqualValues(t, 1, requests.Load())
}
