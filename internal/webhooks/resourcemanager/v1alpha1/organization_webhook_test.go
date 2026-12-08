package v1alpha1

import (
	"context"
	"fmt"
	"slices"
	"testing"

	resourcemanagercontroller "go.miloapis.com/milo/internal/controllers/resourcemanager"
	iamv1alpha1 "go.miloapis.com/milo/pkg/apis/iam/v1alpha1"
	resourcemanagerv1alpha1 "go.miloapis.com/milo/pkg/apis/resourcemanager/v1alpha1"
	"go.miloapis.com/milo/pkg/features"
	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

func withFeatureGate(t *testing.T, enabled bool) {
	t.Helper()
	if err := utilfeature.DefaultMutableFeatureGate.SetFromMap(map[string]bool{
		string(features.UnifiedOrganizations): enabled,
	}); err != nil {
		t.Fatalf("failed to set feature gate: %v", err)
	}
	t.Cleanup(func() {
		_ = utilfeature.DefaultMutableFeatureGate.SetFromMap(map[string]bool{
			string(features.UnifiedOrganizations): false,
		})
	})
}

func organizationAdmissionContext(t *testing.T, userInfo authenticationv1.UserInfo) context.Context {
	t.Helper()
	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			UserInfo: userInfo,
		},
	}
	ctx := admission.NewContextWithRequest(context.Background(), req)
	return ctx
}

// provisionerClient answers SubjectAccessReviews for the provision verb on
// organizations, allowing only the given usernames.
func provisionerClient(scheme *runtime.Scheme, provisioners []string, objs ...client.Object) client.Client {
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			review, ok := obj.(*authorizationv1.SubjectAccessReview)
			if !ok {
				return c.Create(ctx, obj, opts...)
			}
			attrs := review.Spec.ResourceAttributes
			review.Status.Allowed = attrs != nil &&
				attrs.Group == resourcemanagerv1alpha1.GroupVersion.Group &&
				attrs.Resource == "organizations" &&
				attrs.Verb == OrganizationProvisionVerb &&
				slices.Contains(provisioners, review.Spec.User)
			return nil
		},
	}).Build()
}

// reviewStatusClient answers every SubjectAccessReview with the given status.
func reviewStatusClient(scheme *runtime.Scheme, status authorizationv1.SubjectAccessReviewStatus, objs ...client.Object) client.Client {
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			review, ok := obj.(*authorizationv1.SubjectAccessReview)
			if !ok {
				return c.Create(ctx, obj, opts...)
			}
			review.Status = status
			return nil
		},
	}).Build()
}

const provisionerUsername = "system:control@crm.miloapis.com"

func TestCanProvisionOrganizations(t *testing.T) {
	scheme := runtime.NewScheme()
	utilruntime.Must(resourcemanagerv1alpha1.AddToScheme(scheme))
	userInfo := authenticationv1.UserInfo{
		Username: provisionerUsername,
		Groups:   []string{"system:authenticated"},
	}

	tests := map[string]struct {
		status      authorizationv1.SubjectAccessReviewStatus
		want        bool
		expectError bool
	}{
		"allowed":           {status: authorizationv1.SubjectAccessReviewStatus{Allowed: true}, want: true},
		"no opinion":        {status: authorizationv1.SubjectAccessReviewStatus{}},
		"explicitly denied": {status: authorizationv1.SubjectAccessReviewStatus{Denied: true}},
		"allowed despite an evaluation error": {
			status: authorizationv1.SubjectAccessReviewStatus{Allowed: true, EvaluationError: "one authorizer failed"},
			want:   true,
		},
		"denied despite an evaluation error": {
			status: authorizationv1.SubjectAccessReviewStatus{Denied: true, EvaluationError: "one authorizer failed"},
		},
		"inconclusive": {
			status:      authorizationv1.SubjectAccessReviewStatus{EvaluationError: "authorizer unavailable"},
			expectError: true,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := canProvisionOrganizations(context.Background(), reviewStatusClient(scheme, tt.status), userInfo)
			if tt.expectError {
				if err == nil {
					t.Fatalf("canProvisionOrganizations() = %t, want an error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("canProvisionOrganizations() error = %v", err)
			}
			if got != tt.want {
				t.Fatalf("canProvisionOrganizations() = %t, want %t", got, tt.want)
			}
		})
	}
}

func TestOrganizationMutator_Default(t *testing.T) {
	scheme := runtime.NewScheme()
	utilruntime.Must(resourcemanagerv1alpha1.AddToScheme(scheme))

	mutator := &OrganizationMutator{client: provisionerClient(scheme, []string{provisionerUsername})}

	t.Run("legacy mode leaves user-chosen name and type", func(t *testing.T) {
		withFeatureGate(t, false)
		org := &resourcemanagerv1alpha1.Organization{
			ObjectMeta: metav1.ObjectMeta{Name: "acme-corp"},
			Spec: resourcemanagerv1alpha1.OrganizationSpec{
				Type: resourcemanagerv1alpha1.OrganizationTypeStandard,
			},
		}
		ctx := organizationAdmissionContext(t, authenticationv1.UserInfo{
			Username: "user@example.com",
			Groups:   []string{"system:authenticated"},
		})

		if err := mutator.Default(ctx, org); err != nil {
			t.Fatalf("Default() error = %v", err)
		}
		if org.Name != "acme-corp" {
			t.Fatalf("name = %q, want acme-corp", org.Name)
		}
		if org.Spec.Type != resourcemanagerv1alpha1.OrganizationTypeStandard {
			t.Fatalf("type = %q, want Standard", org.Spec.Type)
		}
		assertHasOrganizationNamespaceFinalizer(t, org)
	})

	t.Run("sets the namespace finalizer regardless of the feature gate", func(t *testing.T) {
		withFeatureGate(t, false)
		org := &resourcemanagerv1alpha1.Organization{
			ObjectMeta: metav1.ObjectMeta{Name: "acme-corp"},
		}
		ctx := organizationAdmissionContext(t, authenticationv1.UserInfo{
			Username: "user@example.com",
			Groups:   []string{"system:authenticated"},
		})

		if err := mutator.Default(ctx, org); err != nil {
			t.Fatalf("Default() error = %v", err)
		}
		assertHasOrganizationNamespaceFinalizer(t, org)
	})

	t.Run("unified mode strips type and defaults generateName", func(t *testing.T) {
		withFeatureGate(t, true)
		org := &resourcemanagerv1alpha1.Organization{
			Spec: resourcemanagerv1alpha1.OrganizationSpec{
				Type: resourcemanagerv1alpha1.OrganizationTypePersonal,
			},
		}
		ctx := organizationAdmissionContext(t, authenticationv1.UserInfo{
			Username: "user@example.com",
			UID:      "uid-123",
			Groups:   []string{"system:authenticated"},
		})

		if err := mutator.Default(ctx, org); err != nil {
			t.Fatalf("Default() error = %v", err)
		}
		if org.Spec.Type != "" {
			t.Fatalf("type = %q, want empty", org.Spec.Type)
		}
		if org.GenerateName != "org-" {
			t.Fatalf("generateName = %q, want org-", org.GenerateName)
		}
		if org.Annotations[resourcemanagerv1alpha1.OrganizationCreatorUserUIDAnnotation] != "uid-123" {
			t.Fatalf("creator annotation = %q, want uid-123", org.Annotations[resourcemanagerv1alpha1.OrganizationCreatorUserUIDAnnotation])
		}
		assertHasOrganizationNamespaceFinalizer(t, org)
	})

	t.Run("unified mode leaves a provisioner's name and type", func(t *testing.T) {
		withFeatureGate(t, true)
		org := &resourcemanagerv1alpha1.Organization{
			ObjectMeta: metav1.ObjectMeta{Name: "acme-corp"},
			Spec: resourcemanagerv1alpha1.OrganizationSpec{
				Type: resourcemanagerv1alpha1.OrganizationTypeStandard,
			},
		}
		ctx := organizationAdmissionContext(t, authenticationv1.UserInfo{
			Username: provisionerUsername,
			Groups:   []string{"system:authenticated"},
		})

		if err := mutator.Default(ctx, org); err != nil {
			t.Fatalf("Default() error = %v", err)
		}
		if org.Name != "acme-corp" || org.GenerateName != "" {
			t.Fatalf("name/generateName = %q/%q, want acme-corp and none", org.Name, org.GenerateName)
		}
		if org.Spec.Type != resourcemanagerv1alpha1.OrganizationTypeStandard {
			t.Fatalf("type = %q, want Standard", org.Spec.Type)
		}
		if _, ok := org.Annotations[resourcemanagerv1alpha1.OrganizationCreatorUserUIDAnnotation]; ok {
			t.Fatal("creator annotation set on a provisioner's organization")
		}
		assertHasOrganizationNamespaceFinalizer(t, org)
	})

	t.Run("unified mode drops a creator annotation a provisioner sets", func(t *testing.T) {
		withFeatureGate(t, true)
		org := &resourcemanagerv1alpha1.Organization{
			ObjectMeta: metav1.ObjectMeta{
				Name: "acme-corp",
				Annotations: map[string]string{
					resourcemanagerv1alpha1.OrganizationCreatorUserUIDAnnotation: "someone-else",
				},
			},
		}
		ctx := organizationAdmissionContext(t, authenticationv1.UserInfo{
			Username: provisionerUsername,
			Groups:   []string{"system:authenticated"},
		})

		if err := mutator.Default(ctx, org); err != nil {
			t.Fatalf("Default() error = %v", err)
		}
		if v, ok := org.Annotations[resourcemanagerv1alpha1.OrganizationCreatorUserUIDAnnotation]; ok {
			t.Fatalf("creator annotation = %q, want it removed", v)
		}
	})

	t.Run("refuses the request when the access check is inconclusive", func(t *testing.T) {
		withFeatureGate(t, true)
		inconclusive := &OrganizationMutator{client: reviewStatusClient(scheme, authorizationv1.SubjectAccessReviewStatus{
			EvaluationError: "authorizer unavailable",
		})}
		org := &resourcemanagerv1alpha1.Organization{
			ObjectMeta: metav1.ObjectMeta{Name: "acme-corp"},
			Spec: resourcemanagerv1alpha1.OrganizationSpec{
				Type: resourcemanagerv1alpha1.OrganizationTypeStandard,
			},
		}
		ctx := organizationAdmissionContext(t, authenticationv1.UserInfo{
			Username: provisionerUsername,
			UID:      "uid-123",
			Groups:   []string{"system:authenticated"},
		})

		if err := inconclusive.Default(ctx, org); err == nil {
			t.Fatal("Default() expected an error when the access check is inconclusive")
		}
		if org.Spec.Type != resourcemanagerv1alpha1.OrganizationTypeStandard {
			t.Fatalf("type = %q, want it left as Standard", org.Spec.Type)
		}
		if _, ok := org.Annotations[resourcemanagerv1alpha1.OrganizationCreatorUserUIDAnnotation]; ok {
			t.Fatal("creator annotation set after an inconclusive access check")
		}
	})
}

// assertHasOrganizationNamespaceFinalizer fails the test unless org carries
// the finalizer that gates its deletion on its namespace's owner reference
// being confirmed. It must be set synchronously here, at admission, since a
// finalizer added only by the controller's first reconcile would miss an
// Organization deleted before that reconcile ever runs.
func assertHasOrganizationNamespaceFinalizer(t *testing.T, org *resourcemanagerv1alpha1.Organization) {
	t.Helper()
	for _, f := range org.Finalizers {
		if f == resourcemanagercontroller.OrganizationNamespaceFinalizer {
			return
		}
	}
	t.Fatalf("finalizers = %#v, want %q", org.Finalizers, resourcemanagercontroller.OrganizationNamespaceFinalizer)
}

func TestOrganizationValidator_ValidateCreate(t *testing.T) {
	scheme := runtime.NewScheme()
	utilruntime.Must(resourcemanagerv1alpha1.AddToScheme(scheme))
	utilruntime.Must(iamv1alpha1.AddToScheme(scheme))
	utilruntime.Must(corev1.AddToScheme(scheme))

	user := &iamv1alpha1.User{
		ObjectMeta: metav1.ObjectMeta{
			Name: "user-123",
			UID:  "uid-123",
		},
	}
	fakeClient := provisionerClient(scheme, []string{provisionerUsername}, user)
	validator := &OrganizationValidator{client: fakeClient}

	t.Run("legacy mode accepts user-chosen name and type", func(t *testing.T) {
		withFeatureGate(t, false)
		org := &resourcemanagerv1alpha1.Organization{
			ObjectMeta: metav1.ObjectMeta{Name: "acme-corp"},
			Spec: resourcemanagerv1alpha1.OrganizationSpec{
				Type: resourcemanagerv1alpha1.OrganizationTypeStandard,
			},
		}
		ctx := organizationAdmissionContext(t, authenticationv1.UserInfo{
			UID:    "uid-123",
			Groups: []string{"system:authenticated"},
		})
		dryRun := true
		ctx = admission.NewContextWithRequest(ctx, admission.Request{
			AdmissionRequest: admissionv1.AdmissionRequest{
				UserInfo: authenticationv1.UserInfo{
					UID:    "uid-123",
					Groups: []string{"system:authenticated"},
				},
				DryRun: &dryRun,
			},
		})

		if _, err := validator.ValidateCreate(ctx, org); err != nil {
			t.Fatalf("ValidateCreate() error = %v", err)
		}
	})

	t.Run("legacy mode requires type", func(t *testing.T) {
		withFeatureGate(t, false)
		org := &resourcemanagerv1alpha1.Organization{
			ObjectMeta: metav1.ObjectMeta{Name: "acme-corp"},
		}
		ctx := organizationAdmissionContext(t, authenticationv1.UserInfo{
			Groups: []string{"system:authenticated"},
		})

		if _, err := validator.ValidateCreate(ctx, org); err == nil {
			t.Fatal("ValidateCreate() expected type validation error")
		}
	})

	t.Run("unified mode rejects user-chosen name", func(t *testing.T) {
		withFeatureGate(t, true)
		org := &resourcemanagerv1alpha1.Organization{
			ObjectMeta: metav1.ObjectMeta{Name: "acme-corp"},
		}
		ctx := organizationAdmissionContext(t, authenticationv1.UserInfo{
			Groups: []string{"system:authenticated"},
		})

		if _, err := validator.ValidateCreate(ctx, org); err == nil {
			t.Fatal("ValidateCreate() expected name validation error")
		}
	})

	t.Run("unified mode accepts generateName prefix", func(t *testing.T) {
		withFeatureGate(t, true)
		org := &resourcemanagerv1alpha1.Organization{
			ObjectMeta: metav1.ObjectMeta{GenerateName: "org-"},
		}
		ctx := organizationAdmissionContext(t, authenticationv1.UserInfo{
			Groups: []string{"system:authenticated"},
		})
		dryRun := true
		ctx = admission.NewContextWithRequest(ctx, admission.Request{
			AdmissionRequest: admissionv1.AdmissionRequest{
				UserInfo: authenticationv1.UserInfo{
					Groups: []string{"system:authenticated"},
				},
				DryRun: &dryRun,
			},
		})

		if _, err := validator.ValidateCreate(ctx, org); err != nil {
			t.Fatalf("ValidateCreate() error = %v", err)
		}
	})

	t.Run("unified mode lets a provisioner choose the name without becoming owner", func(t *testing.T) {
		withFeatureGate(t, true)
		org := &resourcemanagerv1alpha1.Organization{
			ObjectMeta: metav1.ObjectMeta{Name: "acme-corp"},
			Spec: resourcemanagerv1alpha1.OrganizationSpec{
				Type: resourcemanagerv1alpha1.OrganizationTypeStandard,
			},
		}
		ctx := organizationAdmissionContext(t, authenticationv1.UserInfo{
			Username: provisionerUsername,
			Groups:   []string{"system:authenticated"},
		})

		if _, err := validator.ValidateCreate(ctx, org); err != nil {
			t.Fatalf("ValidateCreate() error = %v", err)
		}
		var memberships resourcemanagerv1alpha1.OrganizationMembershipList
		if err := fakeClient.List(context.Background(), &memberships); err != nil {
			t.Fatalf("listing memberships: %v", err)
		}
		if len(memberships.Items) != 0 {
			t.Fatalf("memberships = %d, want none for a provisioner", len(memberships.Items))
		}
	})

	t.Run("refuses the request when the access check fails", func(t *testing.T) {
		withFeatureGate(t, true)
		failing := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				return context.DeadlineExceeded
			},
		}).Build()
		org := &resourcemanagerv1alpha1.Organization{
			ObjectMeta: metav1.ObjectMeta{GenerateName: "org-"},
		}
		ctx := organizationAdmissionContext(t, authenticationv1.UserInfo{
			Username: provisionerUsername,
			Groups:   []string{"system:authenticated"},
		})

		if _, err := (&OrganizationValidator{client: failing}).ValidateCreate(ctx, org); err == nil {
			t.Fatal("ValidateCreate() expected an error when the access check fails")
		}
	})

	t.Run("refuses the request when the access check is inconclusive", func(t *testing.T) {
		withFeatureGate(t, true)
		inconclusive := reviewStatusClient(scheme, authorizationv1.SubjectAccessReviewStatus{
			EvaluationError: "authorizer unavailable",
		}, user.DeepCopy())
		org := &resourcemanagerv1alpha1.Organization{
			ObjectMeta: metav1.ObjectMeta{Name: "org-abc"},
		}
		ctx := organizationAdmissionContext(t, authenticationv1.UserInfo{
			Username: "user@example.com",
			UID:      "user-123",
			Groups:   []string{"system:authenticated"},
		})

		if _, err := (&OrganizationValidator{client: inconclusive}).ValidateCreate(ctx, org); err == nil {
			t.Fatal("ValidateCreate() expected an error when the access check is inconclusive")
		}
		var memberships resourcemanagerv1alpha1.OrganizationMembershipList
		if err := inconclusive.List(context.Background(), &memberships); err != nil {
			t.Fatalf("listing memberships: %v", err)
		}
		if len(memberships.Items) != 0 {
			t.Fatalf("memberships = %d, want none after an inconclusive access check", len(memberships.Items))
		}
	})

	t.Run("an ordinary user still becomes owner when the access check denies", func(t *testing.T) {
		withFeatureGate(t, true)
		denying := reviewStatusClient(scheme, authorizationv1.SubjectAccessReviewStatus{}, user.DeepCopy())
		org := &resourcemanagerv1alpha1.Organization{
			ObjectMeta: metav1.ObjectMeta{Name: "org-abc"},
		}
		ctx := organizationAdmissionContext(t, authenticationv1.UserInfo{
			Username: "user@example.com",
			UID:      "user-123",
			Groups:   []string{"system:authenticated"},
		})

		if _, err := (&OrganizationValidator{client: denying}).ValidateCreate(ctx, org); err != nil {
			t.Fatalf("ValidateCreate() error = %v", err)
		}
		var memberships resourcemanagerv1alpha1.OrganizationMembershipList
		if err := denying.List(context.Background(), &memberships); err != nil {
			t.Fatalf("listing memberships: %v", err)
		}
		if len(memberships.Items) != 1 {
			t.Fatalf("memberships = %d, want the owner membership", len(memberships.Items))
		}
	})
}

func TestValidateOrganizationUpdate_CreatorAnnotation(t *testing.T) {
	const key = resourcemanagerv1alpha1.OrganizationCreatorUserUIDAnnotation

	org := func(annotations map[string]string) *resourcemanagerv1alpha1.Organization {
		return &resourcemanagerv1alpha1.Organization{
			ObjectMeta: metav1.ObjectMeta{Name: "org-abc", Annotations: annotations},
			Spec:       resourcemanagerv1alpha1.OrganizationSpec{Type: resourcemanagerv1alpha1.OrganizationTypeStandard},
		}
	}

	tests := map[string]struct {
		old, new    map[string]string
		expectError bool
	}{
		"absent on both":           {old: nil, new: map[string]string{"other": "x"}},
		"unchanged before removal": {old: map[string]string{key: "creator"}, new: map[string]string{key: "creator"}},
		"removed by the bootstrap": {old: map[string]string{key: "creator"}, new: map[string]string{}},
		"added after creation":     {old: nil, new: map[string]string{key: "someone-else"}, expectError: true},
		"added with an empty value, which the bootstrap ignores": {old: nil, new: map[string]string{key: ""}},
		"changed to another user":                                {old: map[string]string{key: "creator"}, new: map[string]string{key: "someone-else"}, expectError: true},
	}

	for _, unified := range []bool{true, false} {
		for name, tt := range tests {
			t.Run(fmt.Sprintf("unified=%t/%s", unified, name), func(t *testing.T) {
				withFeatureGate(t, unified)
				errs := validateOrganizationUpdate(org(tt.old), org(tt.new))
				if tt.expectError {
					if len(errs) != 1 || errs[0].Field != "metadata.annotations["+key+"]" {
						t.Fatalf("expected one error on the creator annotation, got %v", errs)
					}
					return
				}
				if len(errs) != 0 {
					t.Fatalf("expected no errors, got %v", errs)
				}
			})
		}
	}
}
