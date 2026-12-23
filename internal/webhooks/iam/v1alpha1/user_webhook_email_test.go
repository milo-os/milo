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

func TestValidateUpdate_EmailNeedsKnownProvider(t *testing.T) {
	const (
		current  = "current@example.com"
		wanted   = "wanted@example.com"
		googleID = "1"
		noneLeft = "no verified identity providers"
		noList   = "email changes are not available"
	)
	known := []string{googleID}
	// What zitadel-provider returns for a user with no linked provider: the username is the login name
	local := identity("zitadel-local", "Email", wanted)

	for name, tt := range map[string]struct {
		providerIDs []string
		identities  []identityv1alpha1.UserIdentity
		refused     string // part of the message, empty when the change is accepted
	}{
		"no identity": {providerIDs: known, refused: noneLeft},
		"a known provider": {
			providerIDs: known, identities: []identityv1alpha1.UserIdentity{identity(googleID, "Google", wanted)},
		},
		"a known provider under another name": {
			providerIDs: known, identities: []identityv1alpha1.UserIdentity{identity(googleID, googleID, wanted)},
		},
		"a known provider beside the local identity": {
			providerIDs: known, identities: []identityv1alpha1.UserIdentity{local, identity(googleID, "Google", wanted)},
		},
		"a known provider, listed with spaces": {
			providerIDs: []string{"2", " " + googleID + " "},
			identities:  []identityv1alpha1.UserIdentity{identity(googleID, "Google", wanted)},
		},
		"a known provider with another email beside the local identity": {
			providerIDs: known,
			identities:  []identityv1alpha1.UserIdentity{local, identity(googleID, "Google", "other@example.com")},
			refused:     "Available verified emails: [other@example.com]",
		},
		"the local identity": {
			providerIDs: known, identities: []identityv1alpha1.UserIdentity{local}, refused: noneLeft,
		},
		"the local identity under another ID": {
			providerIDs: known, identities: []identityv1alpha1.UserIdentity{identity("local", "Email", wanted)}, refused: noneLeft,
		},
		"the local identity named like a known provider": {
			providerIDs: known, identities: []identityv1alpha1.UserIdentity{identity("zitadel-local", "Google", wanted)}, refused: noneLeft,
		},
		"an unknown provider": {
			providerIDs: known, identities: []identityv1alpha1.UserIdentity{identity("2", "GitHub", wanted)}, refused: noneLeft,
		},
		"an unknown provider named like a known one": {
			providerIDs: known, identities: []identityv1alpha1.UserIdentity{identity("2", "Google", wanted)}, refused: noneLeft,
		},
		"an empty provider ID": {
			providerIDs: known, identities: []identityv1alpha1.UserIdentity{identity("", "Google", wanted)}, refused: noneLeft,
		},
		"an empty provider ID and blank entries in the list": {
			providerIDs: []string{"", " ", googleID}, identities: []identityv1alpha1.UserIdentity{identity("", "Google", wanted)}, refused: noneLeft,
		},
		"only blank entries in the list": {
			providerIDs: []string{"", " "}, identities: []identityv1alpha1.UserIdentity{identity("", "Google", wanted)}, refused: noList,
		},
		"no list": {
			identities: []identityv1alpha1.UserIdentity{identity(googleID, "Google", wanted), identity("", "", wanted)}, refused: noList,
		},
	} {
		t.Run(name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, identityv1alpha1.AddToScheme(scheme))
			validator := &UserValidator{
				scheme: scheme, restConfig: serveIdentities(t, tt.identities),
				verifiedEmailProviderIDs: providerIDSet(tt.providerIDs),
			}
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
