package storagemode

import (
	"net/http"
	"regexp"
)

// leasePath matches a Lease or the Lease collection, under any project prefix.
var leasePath = regexp.MustCompile(`/apis/coordination\.k8s\.io/[^/]+/(namespaces/[^/]+/)?leases(/[^/]+)?$`)

// WithoutLeaseRetryAfter drops Retry-After from 429s to the server's own
// Lease writes, so client-go returns the rejection instead of retrying it.
// The loopback client reaches only this server, which keeps rejecting Lease
// writes until it exits; retried, each write holds a caller such as the
// identity Lease controller, whose Stop blocks shutdown, for ten seconds.
func WithoutLeaseRetryAfter(rt http.RoundTripper) http.RoundTripper {
	return roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		resp, err := rt.RoundTrip(req)
		if err == nil && resp.StatusCode == http.StatusTooManyRequests && req.Method != http.MethodGet && leasePath.MatchString(req.URL.Path) {
			resp.Header.Del("Retry-After")
		}
		return resp, err
	})
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }
