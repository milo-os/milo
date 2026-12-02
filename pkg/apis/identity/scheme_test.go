package identity_test

import (
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	identityapi "go.miloapis.com/milo/pkg/apis/identity"
	identityv1alpha1 "go.miloapis.com/milo/pkg/apis/identity/v1alpha1"
)

func TestInstall_PasskeyFieldSelectorParity(t *testing.T) {
	scheme := runtime.NewScheme()
	identityapi.Install(scheme)

	gvk := schema.GroupVersionKind{
		Group:   identityv1alpha1.SchemeGroupVersion.Group,
		Version: identityv1alpha1.SchemeGroupVersion.Version,
		Kind:    "Passkey",
	}

	label, value, err := scheme.ConvertFieldLabel(gvk, "status.userUID", "user-123")
	if err != nil {
		t.Fatalf("status.userUID should be an accepted Passkey selector: %v", err)
	}
	if label != "status.userUID" || value != "user-123" {
		t.Fatalf("got (%q, %q), want (\"status.userUID\", \"user-123\")", label, value)
	}

	// A label the conversion func doesn't recognize is passed through as
	// ("", "", nil) by the shared userScopedSelector closure — mirrors the
	// exact behavior already relied on for Session/UserIdentity.
	label, value, err = scheme.ConvertFieldLabel(gvk, "status.displayName", "x")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if label != "" || value != "" {
		t.Fatalf("status.displayName should not be recognized as a Passkey selector, got (%q, %q)", label, value)
	}
}

func identityGVK(kind string) schema.GroupVersionKind {
	return schema.GroupVersionKind{
		Group:   identityv1alpha1.SchemeGroupVersion.Group,
		Version: identityv1alpha1.SchemeGroupVersion.Version,
		Kind:    kind,
	}
}

func TestInstall_SessionFieldSelectors(t *testing.T) {
	scheme := runtime.NewScheme()
	identityapi.Install(scheme)
	gvk := identityGVK("Session")

	tests := []struct {
		name      string
		label     string
		value     string
		wantLabel string
		wantValue string
	}{
		{name: "status.active is accepted", label: "status.active", value: "true", wantLabel: "status.active", wantValue: "true"},
		{name: "status.userUID is accepted", label: "status.userUID", value: "user-123", wantLabel: "status.userUID", wantValue: "user-123"},
		{name: "metadata.name is accepted", label: "metadata.name", value: "s-1", wantLabel: "metadata.name", wantValue: "s-1"},
		{name: "metadata.namespace is accepted", label: "metadata.namespace", value: "ns", wantLabel: "metadata.namespace", wantValue: "ns"},
		{name: "unknown labels are still dropped", label: "status.provider", value: "zitadel", wantLabel: "", wantValue: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			label, value, err := scheme.ConvertFieldLabel(gvk, tt.label, tt.value)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if label != tt.wantLabel || value != tt.wantValue {
				t.Fatalf("got (%q, %q), want (%q, %q)", label, value, tt.wantLabel, tt.wantValue)
			}
		})
	}
}

func TestInstall_StatusActiveIsSessionOnly(t *testing.T) {
	scheme := runtime.NewScheme()
	identityapi.Install(scheme)

	for _, kind := range []string{"UserIdentity", "Passkey"} {
		t.Run(kind, func(t *testing.T) {
			label, value, err := scheme.ConvertFieldLabel(identityGVK(kind), "status.active", "true")
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if label != "" || value != "" {
				t.Fatalf("status.active should not be a %s selector, got (%q, %q)", kind, label, value)
			}
		})
	}
}
