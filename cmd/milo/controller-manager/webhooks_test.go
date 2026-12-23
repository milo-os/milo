// SPDX-License-Identifier: AGPL-3.0-only
package app

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	appsv1 "k8s.io/api/apps/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/meta/testrestmapper"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"k8s.io/kubernetes/third_party/forked/golang/expansion"
	controllerruntime "sigs.k8s.io/controller-runtime"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/yaml"

	iamv1alpha1 "go.miloapis.com/milo/pkg/apis/iam/v1alpha1"
	identityv1alpha1 "go.miloapis.com/milo/pkg/apis/identity/v1alpha1"
)

func TestVerifiedEmailProviderIDsReachUserWebhook(t *testing.T) {
	for name, args := range map[string]func(*testing.T) []string{
		"flag": func(*testing.T) []string {
			return []string{"--verified-email-provider-ids=1,2"}
		},
		"deployment environment variable": func(t *testing.T) []string {
			return deploymentProviderArgs(t, "1,2")
		},
	} {
		t.Run(name, func(t *testing.T) {
			saved := VerifiedEmailProviderIDs
			t.Cleanup(func() { VerifiedEmailProviderIDs = saved })
			require.NoError(t, NewCommand().ParseFlags(args(t)))
			webhooks := serveCoreWebhooks(t)

			for _, email := range []string{"one@example.com", "two@example.com"} {
				response := changeEmail(t, webhooks, email)
				require.True(t, response.Allowed, "%s: %v", email, response.Result)
			}

			response := changeEmail(t, webhooks, "three@example.com")
			require.False(t, response.Allowed)
			require.Contains(t, response.Result.Message,
				"Available verified emails: [one@example.com two@example.com]")
		})
	}
}

// deploymentProviderArgs returns the provider arguments of the shipped Deployment, expanded as the
// kubelet would with VERIFIED_EMAIL_PROVIDER_IDS set to ids.
func deploymentProviderArgs(t *testing.T, ids string) []string {
	t.Helper()
	manifest, err := os.ReadFile("../../../config/controller-manager/base/deployment.yaml")
	require.NoError(t, err)
	var deployment appsv1.Deployment
	require.NoError(t, yaml.UnmarshalStrict(manifest, &deployment))
	require.Len(t, deployment.Spec.Template.Spec.Containers, 1)
	container := deployment.Spec.Template.Spec.Containers[0]

	env := map[string]string{}
	for _, variable := range container.Env {
		env[variable.Name] = variable.Value
	}
	require.Contains(t, env, "VERIFIED_EMAIL_PROVIDER_IDS")
	env["VERIFIED_EMAIL_PROVIDER_IDS"] = ids

	var args []string
	for _, arg := range container.Args {
		if strings.HasPrefix(arg, "--verified-email-provider-ids") {
			args = append(args, expansion.Expand(arg, expansion.MappingFuncFor(env)))
		}
	}
	require.NotEmpty(t, args, "the Deployment doesn't pass --verified-email-provider-ids")
	return args
}

// serveCoreWebhooks registers the core webhooks on a manager that is never started and serves them.
// Its API server answers only what a UserIdentity list needs, with one identity for each of three providers.
func serveCoreWebhooks(t *testing.T) *httptest.Server {
	t.Helper()
	gv := identityv1alpha1.SchemeGroupVersion
	version := metav1.GroupVersionForDiscovery{GroupVersion: gv.String(), Version: gv.Version}
	identity := func(providerID, username string) identityv1alpha1.UserIdentity {
		return identityv1alpha1.UserIdentity{Status: identityv1alpha1.UserIdentityStatus{ProviderID: providerID, Username: username}}
	}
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
			Items: []identityv1alpha1.UserIdentity{
				identity("1", "one@example.com"), identity("2", "two@example.com"), identity("3", "three@example.com"),
			},
		},
	}
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		response, ok := responses[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(response)
	}))
	t.Cleanup(apiServer.Close)

	mgr, err := controllerruntime.NewManager(&rest.Config{Host: apiServer.URL}, controllerruntime.Options{
		Scheme:                 Scheme,
		HealthProbeBindAddress: "0",
		Metrics:                metricsserver.Options{BindAddress: "0"},
		// Field indexes need REST mappings for their types while the webhooks are set up.
		MapperProvider: func(*rest.Config, *http.Client) (meta.RESTMapper, error) {
			return testrestmapper.TestOnlyStaticRESTMapper(Scheme), nil
		},
	})
	require.NoError(t, err)
	require.NoError(t, registerCoreControlPlaneWebhooksWithoutNotes(mgr))

	webhooks := httptest.NewServer(mgr.GetWebhookServer().WebhookMux())
	t.Cleanup(webhooks.Close)
	return webhooks
}

// changeEmail asks the User validating webhook whether a user may change their own email.
func changeEmail(t *testing.T, webhooks *httptest.Server, email string) *admissionv1.AdmissionResponse {
	t.Helper()
	user := func(email string) runtime.RawExtension {
		raw, err := json.Marshal(&iamv1alpha1.User{
			TypeMeta:   metav1.TypeMeta{Kind: "User", APIVersion: iamv1alpha1.SchemeGroupVersion.String()},
			ObjectMeta: metav1.ObjectMeta{Name: "test-user"},
			Spec:       iamv1alpha1.UserSpec{Email: email},
		})
		require.NoError(t, err)
		return runtime.RawExtension{Raw: raw}
	}
	body, err := json.Marshal(admissionv1.AdmissionReview{
		TypeMeta: metav1.TypeMeta{Kind: "AdmissionReview", APIVersion: admissionv1.SchemeGroupVersion.String()},
		Request: &admissionv1.AdmissionRequest{
			UID:       "request",
			Operation: admissionv1.Update,
			UserInfo:  authenticationv1.UserInfo{UID: "test-user", Username: "test-user"},
			OldObject: user("current@example.com"),
			Object:    user(email),
		},
	})
	require.NoError(t, err)

	httpResponse, err := webhooks.Client().Post(webhooks.URL+"/validate-iam-miloapis-com-v1alpha1-user",
		"application/json", bytes.NewReader(body))
	require.NoError(t, err)
	defer func() { _ = httpResponse.Body.Close() }()
	require.Equal(t, http.StatusOK, httpResponse.StatusCode)

	var review admissionv1.AdmissionReview
	require.NoError(t, json.NewDecoder(httpResponse.Body).Decode(&review))
	require.NotNil(t, review.Response)
	return review.Response
}
