package identity_test

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	identityapi "go.miloapis.com/milo/pkg/apis/identity"
	identityv1alpha1 "go.miloapis.com/milo/pkg/apis/identity/v1alpha1"
)

func identityGVK(kind string) schema.GroupVersionKind {
	return identityv1alpha1.SchemeGroupVersion.WithKind(kind)
}

// userScopedLabels are the field selector labels every user-scoped identity
// kind accepts.
var userScopedLabels = []string{"status.userUID", "metadata.name", "metadata.namespace"}

func TestInstall_UserScopedFieldLabels(t *testing.T) {
	scheme := runtime.NewScheme()
	identityapi.Install(scheme)

	tests := []struct {
		kind        string
		supported   []string
		unsupported []string
	}{
		{
			kind:        "Session",
			supported:   append([]string{"status.active", "status.recent"}, userScopedLabels...),
			unsupported: []string{"status.provider", "spec.userUID"},
		},
		{
			kind:        "UserIdentity",
			supported:   userScopedLabels,
			unsupported: []string{"status.active", "status.recent", "status.providerName"},
		},
		{
			kind:        "Passkey",
			supported:   userScopedLabels,
			unsupported: []string{"status.active", "status.recent", "status.displayName"},
		},
	}
	for _, tt := range tests {
		gvk := identityGVK(tt.kind)

		for _, label := range tt.supported {
			t.Run(tt.kind+"/"+label+" is supported", func(t *testing.T) {
				gotLabel, gotValue, err := scheme.ConvertFieldLabel(gvk, label, "v")
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if gotLabel != label || gotValue != "v" {
					t.Fatalf("got (%q, %q), want (%q, %q)", gotLabel, gotValue, label, "v")
				}
			})
		}

		for _, label := range tt.unsupported {
			t.Run(tt.kind+"/"+label+" is rejected", func(t *testing.T) {
				_, _, err := scheme.ConvertFieldLabel(gvk, label, "v")
				if err == nil {
					t.Fatalf("%s should not be a supported %s field label", label, tt.kind)
				}
				if !strings.Contains(err.Error(), label) {
					t.Fatalf("error %q does not name the label %q", err, label)
				}
			})
		}
	}
}
