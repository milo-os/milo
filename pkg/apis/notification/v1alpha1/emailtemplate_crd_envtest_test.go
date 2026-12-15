package v1alpha1

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"
)

var emailTemplateCRDFile = filepath.Join("..", "..", "..", "..", "config", "crd", "bases", "notification", "notification.miloapis.com_emailtemplates.yaml")

// The API server enforces the EmailTemplate schema: an inline template needs a subject, an HTML body,
// and a text body, and a provider template reference makes all three optional. The specs are sent as
// raw JSON so that a case can send an empty string, which a typed client would drop.
func TestEmailTemplateCRDValidation(t *testing.T) {
	ctx, c := startEmailTemplateEnv(t)

	inline := map[string]any{"subject": "Welcome", "htmlBody": "<p>Hi</p>", "textBody": "Hi"}
	ref := map[string]any{"provider": "Resend", "id": "user-welcome"}
	with := func(base map[string]any, key string, value any) map[string]any {
		out := make(map[string]any, len(base)+1)
		for k, v := range base {
			out[k] = v
		}
		if value == nil {
			delete(out, key)
		} else {
			out[key] = value
		}
		return out
	}

	tests := []struct {
		name        string
		spec        map[string]any
		wantMessage string // empty means the API server accepts the spec
	}{
		{name: "inline fields only", spec: inline},
		{name: "provider template only", spec: map[string]any{"providerTemplateRef": ref}},
		{name: "provider template and inline fields", spec: with(inline, "providerTemplateRef", ref)},
		{name: "provider template and only a subject", spec: map[string]any{"providerTemplateRef": ref, "subject": "Welcome"}},
		{name: "neither inline fields nor provider template", spec: map[string]any{},
			wantMessage: "htmlBody is required unless providerTemplateRef is set"},
		{name: "inline mode without a subject", spec: with(inline, "subject", nil),
			wantMessage: "subject is required unless providerTemplateRef is set"},
		// Inline mode only requires the keys to be present, as before providerTemplateRef existed.
		{name: "inline mode with an empty subject", spec: with(inline, "subject", "")},
		{name: "inline mode without an html body", spec: with(inline, "htmlBody", nil),
			wantMessage: "htmlBody is required unless providerTemplateRef is set"},
		{name: "inline mode with an empty text body", spec: with(inline, "textBody", "")},
		{name: "inline mode without a text body", spec: with(inline, "textBody", nil),
			wantMessage: "textBody is required unless providerTemplateRef is set"},
		{name: "unknown provider", spec: map[string]any{"providerTemplateRef": map[string]any{"provider": "Mailgun", "id": "user-welcome"}},
			wantMessage: `spec.providerTemplateRef.provider: Unsupported value: "Mailgun"`},
		{name: "empty template id", spec: map[string]any{"providerTemplateRef": map[string]any{"provider": "Resend", "id": ""}},
			wantMessage: "spec.providerTemplateRef.id: Invalid value"},
		{name: "template id missing", spec: map[string]any{"providerTemplateRef": map[string]any{"provider": "Resend"}},
			wantMessage: "spec.providerTemplateRef.id: Required value"},
	}

	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			obj := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": SchemeGroupVersion.String(),
				"kind":       "EmailTemplate",
				"metadata":   map[string]any{"name": fmt.Sprintf("template-%d", i)},
				"spec":       tt.spec,
			}}
			err := c.Create(ctx, obj)
			if tt.wantMessage == "" {
				require.NoError(t, err)
				return
			}
			require.True(t, apierrors.IsInvalid(err), "expected an invalid error, got %v", err)
			require.ErrorContains(t, err, tt.wantMessage)
		})
	}
}

func startEmailTemplateEnv(t *testing.T) (context.Context, client.Client) {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("KUBEBUILDER_ASSETS must be set in CI; this test needs an envtest API server")
		}
		t.Skip("KUBEBUILDER_ASSETS is not set; run setup-envtest to provide an envtest API server")
	}

	data, err := os.ReadFile(emailTemplateCRDFile)
	require.NoError(t, err)
	var crd apiextensionsv1.CustomResourceDefinition
	require.NoError(t, yaml.Unmarshal(data, &crd))

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	env := &envtest.Environment{CRDs: []*apiextensionsv1.CustomResourceDefinition{&crd}}
	cfg, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { _ = env.Stop() })

	scheme := runtime.NewScheme()
	require.NoError(t, AddToScheme(scheme))
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	require.NoError(t, err)
	return ctx, c
}
