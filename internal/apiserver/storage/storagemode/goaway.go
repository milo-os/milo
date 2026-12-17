package storagemode

import (
	"net/http"

	"k8s.io/apiserver/pkg/endpoints/request"
)

// WithGoawayWhileLeasesMoved closes the connection of each write to a Lease
// that guard rejects, with a GOAWAY on HTTP/2, so the client sends its retry
// on a new connection. Once a move hands Lease writes to the other side's
// servers and the Services select them, the new connection reaches them,
// rather than staying on a server that rejects every renewal until it shuts
// down. Until the Services move, the retry comes back here and is rejected
// again. Requests already on the connection finish.
func WithGoawayWhileLeasesMoved(h http.Handler, guard *Guard) http.Handler {
	if guard == nil {
		return h
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if info, ok := request.RequestInfoFrom(r.Context()); ok && isLeaseWrite(info) && guard.LeasesReadOnly() {
			w.Header().Set("Connection", "close")
		}
		h.ServeHTTP(w, r)
	})
}

func isLeaseWrite(info *request.RequestInfo) bool {
	if !info.IsResourceRequest || info.APIGroup != leaseResource.Group || info.Resource != leaseResource.Resource || info.Subresource != "" {
		return false
	}
	switch info.Verb {
	case "create", "update", "patch", "delete", "deletecollection":
		return true
	}
	return false
}
