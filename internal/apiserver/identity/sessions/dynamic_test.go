package sessions

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	identityv1alpha1 "go.miloapis.com/milo/pkg/apis/identity/v1alpha1"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	authuser "k8s.io/apiserver/pkg/authentication/user"
	apirequest "k8s.io/apiserver/pkg/endpoints/request"
)

// --- helpers ---

func writePEM(dir, name string, b []byte) (string, error) {
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, b, 0o600); err != nil {
		return "", err
	}
	return p, nil
}

// makeSelfSignedServerAndCA spins up a TLS server with a self-signed cert,
// returns the server and a CA PEM that trusts it. Also captures the SNI the
// client sent in the handshake via a channel.
func makeSelfSignedServerAndCA(t *testing.T, handler http.Handler) (*httptest.Server, []byte, <-chan string) {
	t.Helper()

	// Generate a CA
	caKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject: pkix.Name{
			CommonName:   "test-ca",
			Organization: []string{"test"},
		},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
	}
	caDER, _ := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})

	// Server cert (issued by CA)
	srvKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	host := "127.0.0.1"
	ip := net.ParseIP(host)

	srvTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject: pkix.Name{
			CommonName: "test-server",
		},
		NotBefore: time.Now().Add(-time.Hour),
		NotAfter:  time.Now().Add(24 * time.Hour),
		KeyUsage:  x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{
			x509.ExtKeyUsageServerAuth,
		},
		IPAddresses: []net.IP{ip},
		DNSNames:    []string{"localhost", "test.internal"},
	}
	caCert, _ := x509.ParseCertificate(caDER)
	srvDER, _ := x509.CreateCertificate(rand.Reader, srvTmpl, caCert, &srvKey.PublicKey, caKey)

	srvCert := tls.Certificate{
		Certificate: [][]byte{srvDER, caDER}, // include chain
		PrivateKey:  srvKey,
	}

	// Capture SNI
	sniCh := make(chan string, 1)

	ts := httptest.NewUnstartedServer(handler)
	ts.TLS = &tls.Config{
		Certificates: []tls.Certificate{srvCert},
		// Observe SNI
		GetConfigForClient: func(chi *tls.ClientHelloInfo) (*tls.Config, error) {
			select {
			case sniCh <- chi.ServerName:
			default:
			}
			// return nil to use the default config above
			return nil, nil
		},
	}
	ts.StartTLS()

	return ts, caPEM, sniCh
}

// minimalUnstructuredList encodes an empty list for a resource.
func minimalUnstructuredList() *unstructured.UnstructuredList {
	ul := &unstructured.UnstructuredList{}
	ul.SetAPIVersion("example.com/v1")
	ul.SetKind("WidgetList")
	return ul
}

// --- tests ---

func TestNewDynamicProvider_TLSConfig(t *testing.T) {
	tmp := t.TempDir()

	// dummy client cert/key (not required by the server in this test)
	ckey, _ := rsa.GenerateKey(rand.Reader, 2048)
	ckeyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(ckey)})
	certTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(100),
		Subject:      pkix.Name{CommonName: "client"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	certDER, _ := x509.CreateCertificate(rand.Reader, certTmpl, certTmpl, &ckey.PublicKey, ckey)
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER})

	certFile, _ := writePEM(tmp, "client.crt", certPEM)
	keyFile, _ := writePEM(tmp, "client.key", ckeyPEM)

	// fake CA path (we won’t actually use it against a real server here)
	caFile, _ := writePEM(tmp, "ca.crt", []byte("-----BEGIN CERTIFICATE-----\nMIIB...dummy\n-----END CERTIFICATE-----\n"))

	providerURL := "https://api.staging.env.datum.net:30443"

	dp, err := NewDynamicProvider(Config{
		ProviderURL:    providerURL,
		CAFile:         caFile,
		ClientCertFile: certFile,
		ClientKeyFile:  keyFile,
		Timeout:        15 * time.Second,
		ExtrasAllow:    map[string]struct{}{"scopes": {}},
	})
	if err != nil {
		t.Fatalf("NewDynamicProvider: %v", err)
	}

	if dp.base.Host != providerURL {
		t.Fatalf("Host = %q, want %q", dp.base.Host, providerURL)
	}
	if got, want := dp.base.TLSClientConfig.ServerName, "api.staging.env.datum.net"; got != want {
		t.Fatalf("ServerName = %q, want %q", got, want)
	}
	if dp.base.TLSClientConfig.Insecure {
		t.Fatal("Insecure should be false")
	}
	if dp.base.TLSClientConfig.CAFile != caFile {
		t.Fatalf("CAFile = %q, want %q", dp.base.TLSClientConfig.CAFile, caFile)
	}
	if dp.base.TLSClientConfig.CertFile != certFile {
		t.Fatalf("CertFile = %q, want %q", dp.base.TLSClientConfig.CertFile, certFile)
	}
	if dp.base.TLSClientConfig.KeyFile != keyFile {
		t.Fatalf("KeyFile = %q, want %q", dp.base.TLSClientConfig.KeyFile, keyFile)
	}
}

func TestDynForUser_SendsAuthProxyHeadersAndTLS(t *testing.T) {
	gvr := identityv1alpha1.SchemeGroupVersion.WithResource("sessions")

	// Capture request headers
	var gotUser string
	var gotGroups []string
	var gotExtra map[string][]string

	mux := http.NewServeMux()
	path := "/apis/" + gvr.Group + "/" + gvr.Version + "/" + gvr.Resource
	mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
		gotUser = r.Header.Get("X-Remote-User")
		gotGroups = r.Header.Values("X-Remote-Group")

		gotExtra = map[string][]string{}
		for k, vals := range r.Header {
			if strings.HasPrefix(http.CanonicalHeaderKey(k), "X-Remote-Extra-") {
				// Preserve original case-insensitivity by normalizing key
				gotExtra[k] = vals
			}
		}

		ul := minimalUnstructuredList()
		w.Header().Set("Content-Type", "application/json")
		_ = unstructured.UnstructuredJSONScheme.Encode(ul, w)
	})

	// Stand up TLS server w/ custom CA and capture SNI
	ts, caPEM, sniCh := makeSelfSignedServerAndCA(t, mux)
	defer ts.Close()

	url := ts.URL
	wantSNI := "test.internal"

	tmp := t.TempDir()
	caFile, _ := writePEM(tmp, "ca.crt", caPEM)

	// Create provider that talks to our TLS server
	dp, err := NewDynamicProvider(Config{
		ProviderURL: url,
		CAFile:      caFile,
		// client cert optional for this test; server doesn't require it
		Timeout: 5 * time.Second,
		// only allow the "scopes" extra to flow through
		ExtrasAllow: map[string]struct{}{"scopes": {}},
	})
	if err != nil {
		t.Fatalf("NewDynamicProvider: %v", err)
	}
	dp.base.TLSClientConfig.ServerName = "test.internal"

	// Build a user in context
	u := &authuser.DefaultInfo{
		Name:   "jane@example.com",
		UID:    "abcd-1234",
		Groups: []string{"dev", "admins"},
		Extra: map[string][]string{
			"scopes": {"read:widgets", "list:widgets"},
			"other":  {"SHOULD_NOT_PASS"},
		},
	}
	ctx := apirequest.WithUser(context.Background(), u)

	// Call a real method that triggers an HTTP GET to our server
	out, err := dp.ListSessions(ctx, u, nil)
	if err != nil {
		t.Fatalf("ListSessions error: %v", err)
	}
	if out == nil {
		t.Fatalf("expected non-nil SessionList")
	}

	// Assert headers
	if gotUser != "jane@example.com" {
		t.Fatalf("X-Remote-User = %q, want %q", gotUser, "jane@example.com")
	}
	// Order isn’t guaranteed; check membership
	wantGroups := map[string]bool{"dev": true, "admins": true}
	if len(gotGroups) != 2 || !wantGroups[gotGroups[0]] && !wantGroups[gotGroups[1]] {
		t.Fatalf("X-Remote-Group = %v, want both dev and admins", gotGroups)
	}
	// Extras: only allowed key should be present (case-insensitive header map)
	var foundScopes bool
	for k, vals := range gotExtra {
		if strings.EqualFold(k, "X-Remote-Extra-Scopes") {
			foundScopes = true
			if len(vals) != 2 {
				t.Fatalf("X-Remote-Extra-Scopes values = %v, want 2", vals)
			}
		}
		// ensure "other" didn't slip through
		if strings.EqualFold(k, "X-Remote-Extra-Other") {
			t.Fatalf("unexpected X-Remote-Extra-Other present")
		}
	}
	if !foundScopes {
		t.Fatalf("X-Remote-Extra-Scopes header not found")
	}

	// Assert SNI was set to the URL hostname
	select {
	case gotSNI := <-sniCh:
		if gotSNI != wantSNI {
			t.Fatalf("SNI(ServerName) = %q, want %q", gotSNI, wantSNI)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("did not observe ClientHello/SNI")
	}
}

// Sanity check that retry loop doesn’t blow up: server errors once, then succeeds.
func TestListSessions_Retries(t *testing.T) {
	gvr := identityv1alpha1.SchemeGroupVersion.WithResource("sessions")

	var hits int
	mux := http.NewServeMux()
	path := "/apis/" + gvr.Group + "/" + gvr.Version + "/" + gvr.Resource
	mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
		hits++
		if hits == 1 {
			http.Error(w, "try again", http.StatusInternalServerError)
			return
		}
		ul := minimalUnstructuredList()
		w.Header().Set("Content-Type", "application/json")
		_ = unstructured.UnstructuredJSONScheme.Encode(ul, w)
	})

	ts := httptest.NewTLSServer(mux)
	defer ts.Close()

	// trust the httptest server cert
	caPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "CERTIFICATE",
		Bytes: ts.Certificate().Raw, // <- parsed x509 cert, use Raw
	})
	tmp := t.TempDir()
	caFile, _ := writePEM(tmp, "ca.crt", caPEM)

	dp, err := NewDynamicProvider(Config{
		ProviderURL: ts.URL,
		CAFile:      caFile,
		Retries:     1,
	})
	if err != nil {
		t.Fatalf("NewDynamicProvider: %v", err)
	}

	u := &authuser.DefaultInfo{Name: "x"}
	ctx := apirequest.WithUser(context.Background(), u)

	got, err := dp.ListSessions(ctx, u, nil)
	if err != nil {
		t.Fatalf("ListSessions error after retry: %v", err)
	}
	if got == nil {
		t.Fatalf("expected non-nil SessionList")
	}
	if hits != 2 {
		t.Fatalf("expected 2 hits (1 error + 1 success), got %d", hits)
	}
}

// backendStep is one scripted answer from the fake backend.
type backendStep struct {
	status int
	reason metav1.StatusReason
}

var sessionJSON = `{"apiVersion":"identity.miloapis.com/v1alpha1","kind":"Session","metadata":{"name":"s1"}}`

// newScriptedProvider starts a TLS backend that answers every request with the
// next step (the last step repeats) and returns a provider with Retries: 2 plus
// a counter of requests that reached the backend.
func newScriptedProvider(t *testing.T, steps ...backendStep) (*DynamicProvider, authuser.Info, context.Context, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		idx := int(calls.Add(1)) - 1
		if idx >= len(steps) {
			idx = len(steps) - 1
		}
		step := steps[idx]
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(step.status)
		if step.status < 300 {
			if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/sessions") {
				_, _ = w.Write([]byte(`{"apiVersion":"identity.miloapis.com/v1alpha1","kind":"SessionList","items":[]}`))
				return
			}
			_, _ = w.Write([]byte(sessionJSON))
			return
		}
		_ = json.NewEncoder(w).Encode(metav1.Status{
			TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"},
			Status:   metav1.StatusFailure,
			Code:     int32(step.status),
			Reason:   step.reason,
		})
	}))
	t.Cleanup(ts.Close)

	caFile, err := writePEM(t.TempDir(), "ca.crt", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ts.Certificate().Raw}))
	if err != nil {
		t.Fatalf("writePEM: %v", err)
	}
	dp, err := NewDynamicProvider(Config{ProviderURL: ts.URL, CAFile: caFile, Retries: 2})
	if err != nil {
		t.Fatalf("NewDynamicProvider: %v", err)
	}
	u := &authuser.DefaultInfo{Name: "x"}
	return dp, u, apirequest.WithUser(context.Background(), u), &calls
}

func TestSessionCalls_RetryOnlyTransientErrors(t *testing.T) {
	tests := []struct {
		name      string
		steps     []backendStep
		call      func(dp *DynamicProvider, ctx context.Context, u authuser.Info) error
		wantCalls int32
		wantErr   func(error) bool // nil means success expected
	}{
		{
			name:  "get 404 is not retried",
			steps: []backendStep{{http.StatusNotFound, metav1.StatusReasonNotFound}},
			call: func(dp *DynamicProvider, ctx context.Context, u authuser.Info) error {
				_, err := dp.GetSession(ctx, u, "s1")
				return err
			},
			wantCalls: 1,
			wantErr:   apierrors.IsNotFound,
		},
		{
			name:  "get 403 is not retried",
			steps: []backendStep{{http.StatusForbidden, metav1.StatusReasonForbidden}},
			call: func(dp *DynamicProvider, ctx context.Context, u authuser.Info) error {
				_, err := dp.GetSession(ctx, u, "s1")
				return err
			},
			wantCalls: 1,
			wantErr:   apierrors.IsForbidden,
		},
		{
			name:  "delete 404 is not retried",
			steps: []backendStep{{http.StatusNotFound, metav1.StatusReasonNotFound}},
			call: func(dp *DynamicProvider, ctx context.Context, u authuser.Info) error {
				return dp.DeleteSession(ctx, u, "s1")
			},
			wantCalls: 1,
			wantErr:   apierrors.IsNotFound,
		},
		{
			name:  "list 400 is not retried",
			steps: []backendStep{{http.StatusBadRequest, metav1.StatusReasonBadRequest}},
			call: func(dp *DynamicProvider, ctx context.Context, u authuser.Info) error {
				_, err := dp.ListSessions(ctx, u, nil)
				return err
			},
			wantCalls: 1,
			wantErr:   apierrors.IsBadRequest,
		},
		{
			name: "get 503 then 200 succeeds on the second call",
			steps: []backendStep{
				{http.StatusServiceUnavailable, metav1.StatusReasonServiceUnavailable},
				{http.StatusOK, ""},
			},
			call: func(dp *DynamicProvider, ctx context.Context, u authuser.Info) error {
				_, err := dp.GetSession(ctx, u, "s1")
				return err
			},
			wantCalls: 2,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dp, u, ctx, calls := newScriptedProvider(t, tc.steps...)
			err := tc.call(dp, ctx, u)
			if tc.wantErr == nil && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.wantErr != nil && !tc.wantErr(err) {
				t.Fatalf("unexpected error: %v", err)
			}
			if got := calls.Load(); got != tc.wantCalls {
				t.Fatalf("backend calls = %d, want %d", got, tc.wantCalls)
			}
		})
	}
}

// A network failure (here an untrusted server certificate, which client-go does
// not retry on its own) uses every try and returns the last error.
func TestGetSession_RetriesNetworkErrors(t *testing.T) {
	var handshakes atomic.Int32
	ts := httptest.NewUnstartedServer(http.NotFoundHandler())
	ts.TLS = &tls.Config{
		GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
			handshakes.Add(1)
			return nil, nil
		},
	}
	ts.Config.ErrorLog = log.New(io.Discard, "", 0)
	ts.StartTLS()
	t.Cleanup(ts.Close)

	// No CAFile: the client rejects the server certificate on every try.
	dp, err := NewDynamicProvider(Config{ProviderURL: ts.URL, Retries: 2})
	if err != nil {
		t.Fatalf("NewDynamicProvider: %v", err)
	}
	u := &authuser.DefaultInfo{Name: "x"}
	_, err = dp.GetSession(apirequest.WithUser(context.Background(), u), u, "s1")
	if err == nil {
		t.Fatal("expected an error")
	}
	if _, ok := err.(apierrors.APIStatus); ok {
		t.Fatalf("expected a network error, got API status error: %v", err)
	}
	if got := handshakes.Load(); got != 3 {
		t.Fatalf("connection attempts = %d, want 3", got)
	}
}

func TestDeleteSession_RetriedNotFound(t *testing.T) {
	timeout := backendStep{http.StatusGatewayTimeout, metav1.StatusReasonTimeout}
	internal := backendStep{http.StatusInternalServerError, metav1.StatusReasonInternalError}
	unavailable := backendStep{http.StatusServiceUnavailable, metav1.StatusReasonServiceUnavailable}
	tooMany := backendStep{http.StatusTooManyRequests, metav1.StatusReasonTooManyRequests}
	notFound := backendStep{http.StatusNotFound, metav1.StatusReasonNotFound}
	tests := []struct {
		name    string
		steps   []backendStep
		wantErr func(error) bool // nil means success expected
	}{
		{
			name:  "after a timeout the session may be gone already, so it counts as deleted",
			steps: []backendStep{timeout, notFound},
		},
		{
			name:  "after a 500 the provider may have deleted it before failing, so it counts as deleted",
			steps: []backendStep{internal, notFound},
		},
		{
			name:  "a timeout before a 503 still counts, since the first try may have deleted it",
			steps: []backendStep{timeout, unavailable, notFound},
		},
		{
			name:    "after a 503 the provider did nothing, so not found stands",
			steps:   []backendStep{unavailable, notFound},
			wantErr: apierrors.IsNotFound,
		},
		{
			name:    "after a 429 the provider did nothing, so not found stands",
			steps:   []backendStep{tooMany, notFound},
			wantErr: apierrors.IsNotFound,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dp, u, ctx, calls := newScriptedProvider(t, tt.steps...)
			dp.retryDelay = 0
			err := dp.DeleteSession(ctx, u, "s1")
			if tt.wantErr == nil && err != nil {
				t.Fatalf("DeleteSession() = %v, want success", err)
			}
			if tt.wantErr != nil && (err == nil || !tt.wantErr(err)) {
				t.Fatalf("DeleteSession() = %v, want NotFound", err)
			}
			if got, want := calls.Load(), int32(len(tt.steps)); got != want {
				t.Fatalf("backend calls = %d, want %d", got, want)
			}
		})
	}
}

func TestSessionCalls_WaitBetweenTries(t *testing.T) {
	dp, u, ctx, calls := newScriptedProvider(t,
		backendStep{http.StatusServiceUnavailable, metav1.StatusReasonServiceUnavailable},
		backendStep{http.StatusServiceUnavailable, metav1.StatusReasonServiceUnavailable},
		backendStep{http.StatusOK, ""},
	)
	dp.retryDelay = 30 * time.Millisecond
	start := time.Now()
	if _, err := dp.GetSession(ctx, u, "s1"); err != nil {
		t.Fatalf("GetSession() error: %v", err)
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("backend calls = %d, want 3", got)
	}
	if elapsed := time.Since(start); elapsed < 90*time.Millisecond {
		t.Fatalf("three tries took %v, want at least 90ms of waiting (30ms, then 60ms)", elapsed)
	}
}

func TestSessionCalls_StopWhenTheRequestEndsDuringTheWait(t *testing.T) {
	dp, u, ctx, calls := newScriptedProvider(t,
		backendStep{http.StatusServiceUnavailable, metav1.StatusReasonServiceUnavailable},
		backendStep{http.StatusOK, ""},
	)
	dp.retryDelay = 5 * time.Second
	ctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := dp.GetSession(ctx, u, "s1"); err == nil {
		t.Fatal("GetSession() succeeded, want the first try's error once the request ended")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("backend calls = %d, want 1", got)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("GetSession() took %v, want it to stop when the request ended", elapsed)
	}
}

func TestIsRetryable_ContextErrors(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"cancelled", context.Canceled, false},
		{"deadline exceeded", context.DeadlineExceeded, false},
		{"wrapped deadline", fmt.Errorf("get s1: %w", context.DeadlineExceeded), false},
		{"network failure", errors.New("connection reset by peer"), true},
		{"service unavailable", apierrors.NewServiceUnavailable("down"), true},
		{"not found", apierrors.NewNotFound(identityv1alpha1.Resource("sessions"), "s1"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isRetryable(tt.err); got != tt.want {
				t.Fatalf("isRetryable(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

// compile-time “uses” to avoid import pruning during refactors
var _ = identityv1alpha1.SessionList{}

// newStaticProvider starts a TLS backend that answers list requests with
// listBody and get requests with getBody.
func newStaticProvider(t *testing.T, listBody, getBody string) (*DynamicProvider, authuser.Info, context.Context) {
	t.Helper()
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/sessions") {
			_, _ = w.Write([]byte(listBody))
			return
		}
		_, _ = w.Write([]byte(getBody))
	}))
	t.Cleanup(ts.Close)

	caFile, err := writePEM(t.TempDir(), "ca.crt", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ts.Certificate().Raw}))
	if err != nil {
		t.Fatalf("writePEM: %v", err)
	}
	dp, err := NewDynamicProvider(Config{ProviderURL: ts.URL, CAFile: caFile})
	if err != nil {
		t.Fatalf("NewDynamicProvider: %v", err)
	}
	u := &authuser.DefaultInfo{Name: "x"}
	return dp, u, apirequest.WithUser(context.Background(), u)
}

func TestSessionCalls_KeepExpiresAt(t *testing.T) {
	const withExpiry = `{"apiVersion":"identity.miloapis.com/v1alpha1","kind":"Session","metadata":{"name":"s1"},` +
		`"status":{"userUID":"u1","provider":"zitadel","createdAt":"2026-12-01T10:00:00Z","expiresAt":"2026-12-01T22:00:00Z"}}`
	const withoutExpiry = `{"apiVersion":"identity.miloapis.com/v1alpha1","kind":"Session","metadata":{"name":"s2"},` +
		`"status":{"userUID":"u1","provider":"zitadel","createdAt":"2026-12-01T10:00:00Z"}}`
	list := `{"apiVersion":"identity.miloapis.com/v1alpha1","kind":"SessionList","items":[` + withExpiry + `,` + withoutExpiry + `]}`

	dp, u, ctx := newStaticProvider(t, list, withExpiry)
	want := time.Date(2026, 12, 1, 22, 0, 0, 0, time.UTC)

	got, err := dp.ListSessions(ctx, u, nil)
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	if len(got.Items) != 2 {
		t.Fatalf("expected 2 sessions, got %d", len(got.Items))
	}
	if exp := got.Items[0].Status.ExpiresAt; exp == nil || !exp.Time.Equal(want) {
		t.Errorf("list: expiresAt = %v, want %v", exp, want)
	}
	if exp := got.Items[1].Status.ExpiresAt; exp != nil {
		t.Errorf("list: expiresAt = %v, want unset", exp)
	}

	one, err := dp.GetSession(ctx, u, "s1")
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if exp := one.Status.ExpiresAt; exp == nil || !exp.Time.Equal(want) {
		t.Errorf("get: expiresAt = %v, want %v", exp, want)
	}
}
