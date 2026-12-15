package storagemode

import (
	"context"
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

// rejectingServer answers every request as a server whose Lease writes are
// moving does, and counts the requests.
func rejectingServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		status := errLeasesReadOnly.Status()
		status.TypeMeta = metav1.TypeMeta{Kind: "Status", APIVersion: "v1"}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusTooManyRequests)
		require.NoError(t, json.NewEncoder(w).Encode(status))
	}))
	t.Cleanup(srv.Close)
	return srv, &requests
}

// A rejected Lease write returns at once, without client-go's retries, for a
// shared Lease and for one in a project.
func TestWithoutLeaseRetryAfter(t *testing.T) {
	for name, prefix := range map[string]string{
		"shared":  "",
		"project": "/apis/resourcemanager.miloapis.com/v1alpha1/projects/p1/control-plane",
	} {
		t.Run(name, func(t *testing.T) {
			srv, requests := rejectingServer(t)
			cfg := &rest.Config{Host: srv.URL + prefix}
			cfg.Wrap(WithoutLeaseRetryAfter)
			leases := kubernetes.NewForConfigOrDie(cfg).CoordinationV1().Leases("kube-system")

			_, err := leases.Update(context.Background(), &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Name: "apiserver-a"}}, metav1.UpdateOptions{})
			require.True(t, apierrors.IsTooManyRequests(err), "got %v", err)
			require.EqualValues(t, 1, requests.Load())

			err = leases.Delete(context.Background(), "apiserver-a", metav1.DeleteOptions{})
			require.True(t, apierrors.IsTooManyRequests(err), "got %v", err)
			require.EqualValues(t, 2, requests.Load())
		})
	}
}

// Other rejected requests keep their Retry-After, so client-go still retries
// them.
func TestWithoutLeaseRetryAfterKeepsOtherHints(t *testing.T) {
	srv, _ := rejectingServer(t)
	rt := WithoutLeaseRetryAfter(http.DefaultTransport)
	for _, r := range []struct{ method, path string }{
		{http.MethodPut, "/api/v1/namespaces/default/configmaps/c"},
		{http.MethodGet, "/apis/coordination.k8s.io/v1/namespaces/kube-system/leases/apiserver-a"},
		{http.MethodPut, "/apis/coordination.k8s.io/v1/namespaces/kube-system/leases/apiserver-a/status"},
	} {
		req, err := http.NewRequest(r.method, srv.URL+r.path, nil)
		require.NoError(t, err)
		resp, err := rt.RoundTrip(req)
		require.NoError(t, err)
		resp.Body.Close()
		require.Equal(t, "1", resp.Header.Get("Retry-After"), "%s %s", r.method, r.path)
	}
}
