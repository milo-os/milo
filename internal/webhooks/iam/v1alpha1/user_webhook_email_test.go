package v1alpha1

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	iamv1alpha1 "go.miloapis.com/milo/pkg/apis/iam/v1alpha1"
	identityv1alpha1 "go.miloapis.com/milo/pkg/apis/identity/v1alpha1"
	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

func identity(providerID, providerName, username string) identityv1alpha1.UserIdentity {
	return identityv1alpha1.UserIdentity{Status: identityv1alpha1.UserIdentityStatus{
		ProviderID: providerID, ProviderName: providerName, Username: username,
	}}
}

// serveIdentities starts an API server that knows only UserIdentities and returns the given ones.
func serveIdentities(t *testing.T, identities []identityv1alpha1.UserIdentity) *rest.Config {
	t.Helper()
	gv := identityv1alpha1.SchemeGroupVersion
	version := metav1.GroupVersionForDiscovery{GroupVersion: gv.String(), Version: gv.Version}
	responses := map[string]any{
		"/api": metav1.APIVersions{TypeMeta: metav1.TypeMeta{Kind: "APIVersions"}},
		"/apis": metav1.APIGroupList{
			TypeMeta: metav1.TypeMeta{Kind: "APIGroupList", APIVersion: "v1"},
			Groups: []metav1.APIGroup{{
				Name: gv.Group, Versions: []metav1.GroupVersionForDiscovery{version}, PreferredVersion: version,
			}},
		},
		"/apis/" + gv.String(): metav1.APIResourceList{
			TypeMeta:     metav1.TypeMeta{Kind: "APIResourceList", APIVersion: "v1"},
			GroupVersion: gv.String(),
			APIResources: []metav1.APIResource{{Name: "useridentities", Kind: "UserIdentity", Verbs: metav1.Verbs{"list"}}},
		},
		"/apis/" + gv.String() + "/useridentities": identityv1alpha1.UserIdentityList{
			TypeMeta: metav1.TypeMeta{Kind: "UserIdentityList", APIVersion: gv.String()},
			Items:    identities,
		},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		response, ok := responses[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(response)
	}))
	t.Cleanup(server.Close)
	return &rest.Config{Host: server.URL}
}

func TestValidateUpdate_EmailNeedsLinkedProvider(t *testing.T) {
	const (
		current = "current@example.com"
		wanted  = "wanted@example.com"
	)
	// Written out, not the constant: this is the value zitadel-provider sends, see localIdentityProviderID
	local := identity("zitadel-local", "Email", wanted)

	for name, tt := range map[string]struct {
		identities []identityv1alpha1.UserIdentity
		refused    string // part of the message, empty when the change is accepted
	}{
		"no identity": {refused: "no verified identity providers"},
		"only the local identity": {
			identities: []identityv1alpha1.UserIdentity{local}, refused: "no verified identity providers",
		},
		"the local identity beside a provider with another email": {
			identities: []identityv1alpha1.UserIdentity{local, identity("1", "Google", "other@example.com")},
			refused:    "Available verified emails: [other@example.com]",
		},
		"a linked provider": {
			identities: []identityv1alpha1.UserIdentity{identity("1", "Google", wanted)},
		},
		"the local identity beside a linked provider": {
			identities: []identityv1alpha1.UserIdentity{local, identity("1", "Google", wanted)},
		},
	} {
		t.Run(name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, identityv1alpha1.AddToScheme(scheme))
			validator := &UserValidator{scheme: scheme, restConfig: serveIdentities(t, tt.identities)}
			before := &iamv1alpha1.User{
				ObjectMeta: metav1.ObjectMeta{Name: "test-user"},
				Spec:       iamv1alpha1.UserSpec{Email: current},
				// Describes the current email, so it must not count for the wanted one
				Status: iamv1alpha1.UserStatus{EmailVerification: iamv1alpha1.EmailVerificationStateVerified},
			}
			after := before.DeepCopy()
			after.Spec.Email = wanted
			ctx := admission.NewContextWithRequest(context.Background(), admission.Request{
				AdmissionRequest: admissionv1.AdmissionRequest{
					UserInfo: authenticationv1.UserInfo{UID: before.Name, Username: before.Name},
				},
			})

			_, err := validator.ValidateUpdate(ctx, before, after)
			if tt.refused == "" {
				require.NoError(t, err)
				return
			}
			require.True(t, apierrors.IsBadRequest(err), "got %v", err)
			require.ErrorContains(t, err, tt.refused)
		})
	}
}
