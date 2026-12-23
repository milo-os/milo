package v1alpha1_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	crdvalidation "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/validation"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/listtype"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	sigsyaml "sigs.k8s.io/yaml"
)

func readCRD(t *testing.T, path string) apiextensionsv1.CustomResourceDefinition {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := sigsyaml.Unmarshal(raw, &crd); err != nil {
		t.Fatal(err)
	}
	return crd
}

func TestProtectedResourceFieldPermissionValidation(t *testing.T) {
	crd := readCRD(t, filepath.Join(repoRoot(t), "config", "crd", "bases", "iam", "iam.miloapis.com_protectedresources.yaml"))

	// The API server refuses a CRD whose rules could cost too much to run.
	apiextensionsv1.SetDefaults_CustomResourceDefinition(&crd)
	apiextensionsv1.SetDefaults_CustomResourceDefinitionSpec(&crd.Spec)
	var internalCRD apiextensions.CustomResourceDefinition
	if err := apiextensionsv1.Convert_v1_CustomResourceDefinition_To_apiextensions_CustomResourceDefinition(&crd, &internalCRD, nil); err != nil {
		t.Fatal(err)
	}
	internalCRD.Status.StoredVersions = []string{"v1alpha1"}
	if errs := crdvalidation.ValidateCustomResourceDefinition(context.Background(), &internalCRD); len(errs) > 0 {
		t.Fatalf("the API server would refuse the CRD: %v", errs)
	}

	var internalSchema apiextensions.JSONSchemaProps
	if err := apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(crd.Spec.Versions[0].Schema.OpenAPIV3Schema, &internalSchema, nil); err != nil {
		t.Fatal(err)
	}
	validator, _, err := validation.NewSchemaValidator(&internalSchema)
	if err != nil {
		t.Fatal(err)
	}
	structural, err := schema.NewStructural(&internalSchema)
	if err != nil {
		t.Fatal(err)
	}
	celValidator := cel.NewValidator(structural, true, celconfig.PerCallLimit)

	entry := func(permission, path string) map[string]any {
		return map[string]any{"permission": permission, "fieldPath": path}
	}
	cases := map[string]struct {
		entries   []any
		wantError bool
	}{
		"registered permission":     {entries: []any{entry("patch-email", "spec.contactInfo.email")}},
		"unregistered permission":   {entries: []any{entry("patch-other", "spec.other")}, wantError: true},
		"permission without patch-": {entries: []any{entry("delete-email", "spec.contactInfo.email")}, wantError: true},
		"patch itself":              {entries: []any{entry("patch", "spec.contactInfo.email")}, wantError: true},
		"whole spec":                {entries: []any{entry("patch-email", "spec")}, wantError: true},
		"metadata":                  {entries: []any{entry("patch-email", "metadata.finalizers")}, wantError: true},
		"status":                    {entries: []any{entry("patch-email", "status.conditions")}, wantError: true},
		"list item":                 {entries: []any{entry("patch-email", "spec.items[0]")}, wantError: true},
		"trailing dot":              {entries: []any{entry("patch-email", "spec.contactInfo.")}, wantError: true},
		"missing path":              {entries: []any{map[string]any{"permission": "patch-email"}}, wantError: true},
		"repeated permission":       {entries: []any{entry("patch-email", "spec.a"), entry("patch-email", "spec.b")}, wantError: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			obj := map[string]any{"spec": map[string]any{
				"serviceRef": map[string]any{"name": "example.com"},
				"kind":       "Widget", "singular": "widget", "plural": "widgets",
				"permissions":      []any{"get", "patch", "patch-email", "delete-email"},
				"fieldPermissions": tc.entries,
			}}
			errs := validation.ValidateCustomResource(nil, obj, validator)
			errs = append(errs, listtype.ValidateListSetsAndMaps(nil, structural, obj)...)
			celErrs, _ := celValidator.Validate(context.Background(), nil, structural, obj, nil, celconfig.RuntimeCELCostBudget)
			errs = append(errs, celErrs...)
			if (len(errs) > 0) != tc.wantError {
				t.Fatalf("validation errors = %v, want error: %v", errs, tc.wantError)
			}
		})
	}
}
