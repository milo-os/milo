package admission

import (
	"context"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic/fake"

	quotav1alpha1 "go.miloapis.com/milo/pkg/apis/quota/v1alpha1"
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
