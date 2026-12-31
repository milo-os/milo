package v1alpha1_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	crdvalidation "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/validation"
	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"sigs.k8s.io/yaml"

	agreementsv1alpha1 "go.miloapis.com/milo/pkg/apis/agreements/v1alpha1"
	"go.miloapis.com/milo/pkg/server/access"
)

const crdDir = "../../../../config/crd/bases/agreements/"

// shippedCRD reads one of the agreements CRDs as Milo ships it.
func shippedCRD(t *testing.T, resource string) *apiextensionsv1.CustomResourceDefinition {
	t.Helper()
	raw, err := os.ReadFile(crdDir + "agreements.miloapis.com_" + resource + ".yaml")
	if err != nil {
		t.Fatalf("read %s CRD: %v", resource, err)
	}
	crd := &apiextensionsv1.CustomResourceDefinition{}
	if err := yaml.Unmarshal(raw, crd); err != nil {
		t.Fatalf("decode %s CRD: %v", resource, err)
	}
	return crd
}

func internalCRD(t *testing.T, crd *apiextensionsv1.CustomResourceDefinition) *apiextensions.CustomResourceDefinition {
	t.Helper()
	out := &apiextensions.CustomResourceDefinition{}
	if err := apiextensionsv1.Convert_v1_CustomResourceDefinition_To_apiextensions_CustomResourceDefinition(crd, out, nil); err != nil {
		t.Fatalf("convert %s: %v", crd.Name, err)
	}
	return out
}

var resources = []string{"documents", "documentrevisions", "documentacceptances"}

// TestShippedCRDsAreValid runs the API server's own CRD validation, which
// compiles every CEL rule and checks its estimated cost against the limits.
func TestShippedCRDsAreValid(t *testing.T) {
	for _, resource := range resources {
		t.Run(resource, func(t *testing.T) {
			crd := internalCRD(t, shippedCRD(t, resource))
			// The validator checks status against spec; a stored CRD has its
			// storage version recorded.
			crd.Status.StoredVersions = []string{"v1alpha1"}
			if errs := crdvalidation.ValidateCustomResourceDefinition(context.Background(), crd); len(errs) > 0 {
				t.Errorf("CRD is invalid: %v", errs.ToAggregate())
			}
		})
	}
}

// TestShippedAccessRules checks the owner and hidden-field declarations the
// way Milo's API server reads them, so the resources are never refused as
// misdeclared or served without their rule.
func TestShippedAccessRules(t *testing.T) {
	want := map[string]access.Rule{
		"documents":           {HiddenField: "spec.restricted"},
		"documentrevisions":   {HiddenField: "spec.restricted"},
		"documentacceptances": {OwnerField: "spec.accepterRef.name"},
	}
	for _, resource := range resources {
		t.Run(resource, func(t *testing.T) {
			d := access.Declare(shippedCRD(t, resource))
			if !d.Valid() {
				t.Fatalf("access declaration is invalid: %v", d.Error())
			}
			if d.Rule.OwnerField != want[resource].OwnerField || d.Rule.HiddenField != want[resource].HiddenField {
				t.Errorf("rule = %+v, want owner %q and hidden %q", d.Rule, want[resource].OwnerField, want[resource].HiddenField)
			}
		})
	}
}

// celValidator runs a shipped CRD's CEL rules the way the API server does.
type celValidator struct {
	schema    *structuralschema.Structural
	validator *cel.Validator
}

func newCELValidator(t *testing.T, resource string) celValidator {
	t.Helper()
	crd := internalCRD(t, shippedCRD(t, resource))
	// Converting a single-version CRD moves its schema to spec.validation.
	crdSchema := crd.Spec.Validation
	if crdSchema == nil {
		crdSchema = crd.Spec.Versions[0].Schema
	}
	s, err := structuralschema.NewStructural(crdSchema.OpenAPIV3Schema)
	if err != nil {
		t.Fatalf("structural schema for %s: %v", resource, err)
	}
	return celValidator{schema: s, validator: cel.NewValidator(s, true, celconfig.PerCallLimit)}
}

func (v celValidator) expect(t *testing.T, name string, obj, old runtime.Object, wantErr string) {
	t.Helper()
	t.Run(name, func(t *testing.T) {
		got := v.errs(t, obj, old)
		switch {
		case wantErr == "" && got != "":
			t.Errorf("refused: %s", got)
		case wantErr != "" && !strings.Contains(got, wantErr):
			t.Errorf("got %q, want an error containing %q", got, wantErr)
		}
	})
}

// errs validates obj, or the update from old to obj when old isn't nil, and
// returns the error messages, or "" when it passes.
func (v celValidator) errs(t *testing.T, obj, old runtime.Object) string {
	t.Helper()
	toMap := func(o runtime.Object) interface{} {
		if o == nil {
			return nil
		}
		m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(o)
		if err != nil {
			t.Fatalf("convert: %v", err)
		}
		return m
	}
	errs, _ := v.validator.Validate(context.Background(), nil, v.schema, toMap(obj), toMap(old), celconfig.RuntimeCELCostBudget)
	if len(errs) == 0 {
		return ""
	}
	return errs.ToAggregate().Error()
}

func document() *agreementsv1alpha1.Document {
	return &agreementsv1alpha1.Document{
		TypeMeta:   metav1.TypeMeta{APIVersion: "agreements.miloapis.com/v1alpha1", Kind: "Document"},
		ObjectMeta: metav1.ObjectMeta{Name: "terms-of-service"},
		Spec: agreementsv1alpha1.DocumentSpec{
			Title:              "Terms of Service",
			DocumentType:       "TermsOfService",
			Category:           "Legal",
			RequiresAcceptance: true,
		},
	}
}

func TestDocumentRules(t *testing.T) {
	v := newCELValidator(t, "documents")

	v.expect(t, "create", document(), nil, "")

	restricted := document()
	restricted.Spec.AppliesTo = &agreementsv1alpha1.DocumentAppliesTo{Organizations: []string{"acme"}}
	restricted.Spec.Restricted = true
	v.expect(t, "create restricted with appliesTo", restricted, nil, "")

	unflagged := restricted.DeepCopy()
	unflagged.Spec.Restricted = false
	v.expect(t, "appliesTo without restricted", unflagged, nil, "restricted must be true exactly when")

	flagged := document()
	flagged.Spec.Restricted = true
	v.expect(t, "restricted without appliesTo", flagged, nil, "restricted must be true exactly when")

	retitled := document()
	retitled.Spec.Title = "Terms of Use"
	retitled.Spec.Description = "Updated."
	v.expect(t, "change title and description", retitled, document(), "")

	updates := map[string]struct {
		mutate  func(*agreementsv1alpha1.DocumentSpec)
		wantErr string
	}{
		"change documentType":         {func(s *agreementsv1alpha1.DocumentSpec) { s.DocumentType = "PrivacyPolicy" }, "documentType is immutable"},
		"change category":             {func(s *agreementsv1alpha1.DocumentSpec) { s.Category = "Privacy" }, "category is immutable"},
		"remove category":             {func(s *agreementsv1alpha1.DocumentSpec) { s.Category = "" }, "category is immutable"},
		"add jurisdiction":            {func(s *agreementsv1alpha1.DocumentSpec) { s.Jurisdiction = "US" }, "jurisdiction is immutable"},
		"turn off requiresAcceptance": {func(s *agreementsv1alpha1.DocumentSpec) { s.RequiresAcceptance = false }, "requiresAcceptance is immutable"},
		"add supersedes": {func(s *agreementsv1alpha1.DocumentSpec) {
			s.Supersedes = &agreementsv1alpha1.DocumentReference{Name: "other"}
		}, "supersedes is immutable"},
		"add appliesTo": {func(s *agreementsv1alpha1.DocumentSpec) {
			s.AppliesTo = &agreementsv1alpha1.DocumentAppliesTo{Organizations: []string{"acme"}}
			s.Restricted = true
		}, "appliesTo is immutable"},
	}
	for name, u := range updates {
		updated := document()
		u.mutate(&updated.Spec)
		v.expect(t, name, updated, document(), u.wantErr)
	}
}

func revision() *agreementsv1alpha1.DocumentRevision {
	return &agreementsv1alpha1.DocumentRevision{
		TypeMeta:   metav1.TypeMeta{APIVersion: "agreements.miloapis.com/v1alpha1", Kind: "DocumentRevision"},
		ObjectMeta: metav1.ObjectMeta{Name: "terms-of-service-v2-0-0"},
		Spec: agreementsv1alpha1.DocumentRevisionSpec{
			DocumentRef:   agreementsv1alpha1.DocumentReference{Name: "terms-of-service"},
			Version:       "v2.0.0",
			EffectiveDate: metav1.NewTime(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)),
			Content: agreementsv1alpha1.DocumentRevisionContent{
				Format: agreementsv1alpha1.ContentFormatMarkdown,
				Data:   "# Terms of Service\n",
			},
			ExpectedSubjectKinds: []agreementsv1alpha1.SubjectKind{
				{APIGroup: "iam.miloapis.com", Kind: "User"},
				{APIGroup: "resourcemanager.miloapis.com", Kind: "Organization"},
			},
			ExpectedAccepterKinds: []agreementsv1alpha1.AccepterKind{{APIGroup: "iam.miloapis.com", Kind: "User"}},
		},
	}
}

func TestDocumentRevisionRules(t *testing.T) {
	v := newCELValidator(t, "documentrevisions")

	v.expect(t, "create", revision(), nil, "")

	// The largest content the schema allows must still fit the runtime budget
	// for the immutability check.
	large := revision()
	large.Spec.Content.Data = strings.Repeat("x", 262144)
	v.expect(t, "update largest content unchanged", large, large.DeepCopy(), "")

	// The name carries the document and version, so the API server's name
	// uniqueness allows one revision per document and version.
	for _, name := range []string{"terms-of-service-v2-0-0-again", "terms-of-service-v2", "terms-of-service-v1-0-0", "other-v2-0-0", "terms-of-service-abc12"} {
		misnamed := revision()
		misnamed.Name = name
		v.expect(t, "name "+name, misnamed, nil, "metadata.name must be <spec.documentRef.name>-<spec.version")
	}
	if got, want := agreementsv1alpha1.RevisionName("terms-of-service", "v2.10.0"), "terms-of-service-v2-10-0"; got != want {
		t.Errorf("RevisionName = %q, want %q", got, want)
	}
	minor := revision()
	minor.Spec.Version = "v2.10.0"
	minor.Name = agreementsv1alpha1.RevisionName("terms-of-service", "v2.10.0")
	v.expect(t, "name from RevisionName", minor, nil, "")

	mismatched := revision()
	mismatched.Spec.ExpectedSubjectKinds = []agreementsv1alpha1.SubjectKind{{APIGroup: "iam.miloapis.com", Kind: "Organization"}}
	v.expect(t, "subject kind in the wrong group", mismatched, nil, "subject kind must be")

	edited := revision()
	edited.Spec.Content.Data = "# Terms of Service\nEdited.\n"
	v.expect(t, "edit content", edited, revision(), "spec is immutable")

	withStatus := revision()
	withStatus.Status.ContentHash = agreementsv1alpha1.ContentHash(withStatus.Spec.Content.Data)
	v.expect(t, "status-only change", withStatus, revision(), "")
}

// TestDocumentRevisionVersionFormat checks the version pattern through the
// CRD's schema, which the CEL validator above doesn't run. Revision names and
// the order of versions both rely on v<major>.<minor>.<patch> alone.
func TestDocumentRevisionVersionFormat(t *testing.T) {
	crd := internalCRD(t, shippedCRD(t, "documentrevisions"))
	crdSchema := crd.Spec.Validation
	if crdSchema == nil {
		crdSchema = crd.Spec.Versions[0].Schema
	}
	validator, _, err := validation.NewSchemaValidator(crdSchema.OpenAPIV3Schema)
	if err != nil {
		t.Fatalf("schema validator: %v", err)
	}

	tests := map[agreementsv1alpha1.DocumentVersion]bool{
		"v0.1.0":            true,
		"v1.0.0":            true,
		"v10.20.30":         true,
		"v1.0.0-rc.1":       false,
		"v1.0.0-1":          false,
		"v1.0.0+build":      false,
		"v1.0.0-rc.1+build": false,
		"v01.0.0":           false,
		"v1.01.0":           false,
		"v1.0.01":           false,
		"1.0.0":             false,
		"v1.0":              false,
	}
	for version, valid := range tests {
		t.Run(string(version), func(t *testing.T) {
			rev := revision()
			rev.Spec.Version = version
			rev.Name = agreementsv1alpha1.RevisionName(rev.Spec.DocumentRef.Name, version)
			obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(rev)
			if err != nil {
				t.Fatalf("convert: %v", err)
			}
			errs := validation.ValidateCustomResource(nil, obj, validator)
			switch {
			case valid && len(errs) > 0:
				t.Errorf("refused: %v", errs.ToAggregate())
			case !valid && len(errs) == 0:
				t.Error("accepted, want it refused")
			case !valid && (len(errs) != 1 || errs[0].Field != "spec.version" || !strings.Contains(errs[0].Error(), "should match")):
				t.Errorf("got %v, want only the spec.version pattern error", errs.ToAggregate())
			}
		})
	}
}

func acceptance() *agreementsv1alpha1.DocumentAcceptance {
	subject := agreementsv1alpha1.SubjectReference{APIGroup: "iam.miloapis.com", Kind: "User", Name: "u1"}
	acceptedAt := metav1.NewTime(time.Date(2026, 12, 2, 9, 30, 0, 0, time.UTC))
	return &agreementsv1alpha1.DocumentAcceptance{
		TypeMeta:   metav1.TypeMeta{APIVersion: "agreements.miloapis.com/v1alpha1", Kind: "DocumentAcceptance"},
		ObjectMeta: metav1.ObjectMeta{Name: agreementsv1alpha1.AcceptanceName("terms-of-service-v2-0-0", subject, "u1")},
		Spec: agreementsv1alpha1.DocumentAcceptanceSpec{
			DocumentRevisionRef: agreementsv1alpha1.DocumentRevisionReference{
				Name:        "terms-of-service-v2-0-0",
				Version:     "v2.0.0",
				ContentHash: agreementsv1alpha1.ContentHash("# Terms of Service\n"),
			},
			SubjectRef:  subject,
			AccepterRef: &agreementsv1alpha1.AccepterReference{APIGroup: "iam.miloapis.com", Kind: "User", Name: "u1"},
			AcceptedAt:  &acceptedAt,
			Context: agreementsv1alpha1.AcceptanceContext{
				Method:    agreementsv1alpha1.AcceptanceMethodWeb,
				IPAddress: "192.0.2.10",
				Language:  "en-US",
			},
			Signature: agreementsv1alpha1.AcceptanceSignature{Type: agreementsv1alpha1.SignatureTypeCheckbox},
		},
	}
}

func TestDocumentAcceptanceRules(t *testing.T) {
	v := newCELValidator(t, "documentacceptances")

	v.expect(t, "create", acceptance(), nil, "")

	ipv6 := acceptance()
	ipv6.Spec.Context.IPAddress = "2001:db8::1"
	v.expect(t, "IPv6 address", ipv6, nil, "")

	badIP := acceptance()
	badIP.Spec.Context.IPAddress = "not-an-ip"
	v.expect(t, "malformed IP address", badIP, nil, "ipAddress must be an IPv4 or IPv6 address")

	badSubject := acceptance()
	badSubject.Spec.SubjectRef.Kind = "Organization"
	v.expect(t, "subject kind in the wrong group", badSubject, nil, "subject must be")

	forOther := acceptance()
	forOther.Spec.SubjectRef.Name = "u2"
	v.expect(t, "accept for another user", forOther, nil, "a user can accept only on their own behalf")

	forOrg := acceptance()
	forOrg.Spec.SubjectRef = agreementsv1alpha1.SubjectReference{APIGroup: "resourcemanager.miloapis.com", Kind: "Organization", Name: "acme"}
	v.expect(t, "accept for an organization", forOrg, nil, "")

	// The server fills these in before the schema is checked, so a stored
	// acceptance without them means a webhook didn't run.
	missing := map[string]func(*agreementsv1alpha1.DocumentAcceptanceSpec){
		"accepterRef is required":                     func(s *agreementsv1alpha1.DocumentAcceptanceSpec) { s.AccepterRef = nil },
		"acceptedAt is required":                      func(s *agreementsv1alpha1.DocumentAcceptanceSpec) { s.AcceptedAt = nil },
		"documentRevisionRef.contentHash is required": func(s *agreementsv1alpha1.DocumentAcceptanceSpec) { s.DocumentRevisionRef.ContentHash = "" },
	}
	for wantErr, mutate := range missing {
		a := acceptance()
		mutate(&a.Spec)
		v.expect(t, "missing: "+wantErr, a, nil, wantErr)
	}

	moved := acceptance()
	later := metav1.NewTime(moved.Spec.AcceptedAt.Add(time.Hour))
	moved.Spec.AcceptedAt = &later
	v.expect(t, "change acceptedAt", moved, acceptance(), "spec is immutable")
}
