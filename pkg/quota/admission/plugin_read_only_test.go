package admission

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/rest"

	quotav1alpha1 "go.miloapis.com/milo/pkg/apis/quota/v1alpha1"
	milorequest "go.miloapis.com/milo/pkg/request"
)

// readOnlyGuard is storage that refuses every write, as the API server's
// does while its storage moves.
type readOnlyGuard struct{}

var errReadOnly = apierrors.NewTooManyRequests("the API server is read-only while its storage moves; retry later", 5)

func (readOnlyGuard) WriteErr() error { return errReadOnly }

// writableGuard is a storage guard that takes writes.
type writableGuard struct{}

func (writableGuard) WriteErr() error { return nil }

func newReadOnlyTestClient(t *testing.T) *fake.FakeDynamicClient {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := quotav1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return fake.NewSimpleDynamicClient(scheme)
}

// While the storage is read-only, a quota-checked create gets the storage's
// 429 at once, and no claim is written.
func TestReadOnlyStorageRefusesQuotaCheckedCreates(t *testing.T) {
	client := newReadOnlyTestClient(t)
	plugin := newStaleClaimPlugin(t, client, "fixed-claim")
	plugin.SetStorageGuard(readOnlyGuard{})

	err := plugin.Validate(context.Background(), deploymentAttrs("test-deployment", "default"), nil)
	if !apierrors.IsTooManyRequests(err) {
		t.Fatalf("want 429, got %v", err)
	}
	for _, action := range client.Actions() {
		if action.GetVerb() == "create" || action.GetVerb() == "delete" {
			t.Fatalf("the plugin wrote to read-only storage: %v", action)
		}
	}
}

// A claim write the storage refuses with 429 reaches the caller as that 429,
// not as an internal error.
func TestARefusedClaimWriteIsTooManyRequests(t *testing.T) {
	client := newReadOnlyTestClient(t)
	failClaimVerb(client, "create", errReadOnly)
	plugin := newStaleClaimPlugin(t, client, "fixed-claim")
	plugin.SetStorageGuard(writableGuard{})

	err := plugin.Validate(context.Background(), deploymentAttrs("test-deployment", "default"), nil)
	if !apierrors.IsTooManyRequests(err) {
		t.Fatalf("want 429, got %v", err)
	}
}

// refusingServer answers every claim write with the storage's 429 and a
// Retry-After of retryAfter seconds, as the API server does while its storage
// moves, and serves existing as the claim a create finds at its name. It
// counts the writes.
func refusingServer(t *testing.T, existing *unstructured.Unstructured, retryAfter string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var writes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			if existing == nil {
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(asServed(apierrors.NewNotFound(resourceClaimsGVR.GroupResource(), "fixed-claim").Status()))
				return
			}
			_ = json.NewEncoder(w).Encode(existing.Object)
			return
		}
		writes.Add(1)
		w.Header().Set("Retry-After", retryAfter)
		w.WriteHeader(http.StatusTooManyRequests)
		_ = json.NewEncoder(w).Encode(asServed(errReadOnly.Status()))
	}))
	t.Cleanup(srv.Close)
	return srv, &writes
}

// asServed gives status the kind and version the API server writes it with.
func asServed(status metav1.Status) metav1.Status {
	status.TypeMeta = metav1.TypeMeta{Kind: "Status", APIVersion: "v1"}
	return status
}

// A claim write the storage refuses through loopback, because the freeze
// began after the plugin's check, reaches the caller as the 429 with its
// retry hint at once. client-go would otherwise retry it past the request's
// deadline, and the caller got a 504.
func TestALoopbackClaimWriteRefusedByTheStorageIsTooManyRequestsAtOnce(t *testing.T) {
	staleClaim := existingClaim("fixed-claim", "default", nil, "", "")
	staleClaim.SetCreationTimestamp(metav1.NewTime(time.Now().Add(-time.Hour)))
	staleClaim.SetUID("stale")
	staleClaim.SetResourceVersion("1")
	for name, existing := range map[string]*unstructured.Unstructured{
		"the claim's create":             nil,
		"a stale pending claim's delete": staleClaim,
	} {
		t.Run(name, func(t *testing.T) {
			srv, writes := refusingServer(t, existing, "5")
			plugin := newStaleClaimPlugin(t, newReadOnlyTestClient(t), "fixed-claim")
			plugin.SetLoopbackConfig(&rest.Config{Host: srv.URL})
			plugin.SetStorageGuard(writableGuard{})

			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			start := time.Now()
			err := plugin.Validate(ctx, deploymentAttrs("test-deployment", "default"), nil)
			if !apierrors.IsTooManyRequests(err) {
				t.Fatalf("want 429, got %v", err)
			}
			if after, ok := apierrors.SuggestsClientDelay(err); !ok || after != 5 {
				t.Fatalf("want the storage's retry hint of 5s, got %d (%v)", after, ok)
			}
			if elapsed := time.Since(start); elapsed > time.Second {
				t.Fatalf("the plugin answered after %s; want at once", elapsed)
			}
			if n := writes.Load(); n != 1 {
				t.Fatalf("want one write, got %d", n)
			}
		})
	}
}

// freezableGuard is storage whose writes an operator freezes and reopens.
type freezableGuard struct{ frozen atomic.Bool }

func (g *freezableGuard) WriteErr() error {
	if g.frozen.Load() {
		return errReadOnly
	}
	return nil
}

// A freeze that begins after a claim is created holds its grant until writes
// reopen. A grant inside the wait admits the create; a wait that times out
// after the freeze answers with the storage's 429 and retry hint, not a 403
// timeout.
func TestAClaimWaitThroughAFreeze(t *testing.T) {
	for name, tc := range map[string]struct {
		freeze  time.Duration
		grant   bool
		want429 bool
	}{
		"granted once writes reopen":   {freeze: 600 * time.Millisecond, grant: true},
		"reopened but not yet granted": {freeze: 600 * time.Millisecond, want429: true},
		"frozen past the wait":         {freeze: time.Hour, want429: true},
	} {
		t.Run(name, func(t *testing.T) {
			guard := &freezableGuard{}
			plugin := newStaleClaimPlugin(t, newReadOnlyTestClient(t), "fixed-claim")
			plugin.SetStorageGuard(guard)
			plugin.config.ClaimWaitTimeout = 1500 * time.Millisecond
			plugin.awaitClaim = func(ctx context.Context, _ dynamic.ResourceInterface, ref claimRef) ClaimResult {
				guard.frozen.Store(true)
				select {
				case <-time.After(tc.freeze):
					guard.frozen.Store(false)
				case <-ctx.Done():
					return claimWait{ref: ref}.unfinished(ctx, nil)
				}
				if tc.grant {
					return ClaimResult{Granted: true}
				}
				<-ctx.Done()
				return claimWait{ref: ref}.unfinished(ctx, nil)
			}

			err := plugin.Validate(context.Background(), deploymentAttrs("test-deployment", "default"), nil)
			switch {
			case tc.want429 && !apierrors.IsTooManyRequests(err):
				t.Fatalf("want 429, got %v", err)
			case tc.want429:
				if after, ok := apierrors.SuggestsClientDelay(err); !ok || after != 5 {
					t.Fatalf("want the storage's retry hint of 5s, got %d (%v)", after, ok)
				}
			case err != nil:
				t.Fatalf("want admitted, got %v", err)
			}
		})
	}
}

// Without a storage guard, the plugin's clients are what they were before
// storage moves: claims for shared resources use its dynamic client, and
// client-go retries a 429 on a project's claim write as the server asks.
func TestAPluginWithoutAStorageGuardKeepsItsClients(t *testing.T) {
	srv, writes := refusingServer(t, nil, "0")
	plugin := newStaleClaimPlugin(t, newReadOnlyTestClient(t), "fixed-claim")
	plugin.SetLoopbackConfig(&rest.Config{Host: srv.URL})

	shared, err := plugin.getClient(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if shared != plugin.dynamicClient {
		t.Error("claims for shared resources don't use the plugin's dynamic client")
	}

	ctx, cancel := context.WithTimeout(milorequest.WithProject(context.Background(), "p"), 3*time.Second)
	defer cancel()
	if err := plugin.Validate(ctx, deploymentAttrs("test-deployment", "default"), nil); err == nil {
		t.Fatal("want the refused claim write to fail the create")
	}
	if n := writes.Load(); n != 11 {
		t.Fatalf("want the write and client-go's ten retries, got %d writes", n)
	}
}
