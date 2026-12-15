package v1alpha1

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	agreementsv1alpha1 "go.miloapis.com/milo/pkg/apis/agreements/v1alpha1"
)

var documentLog = logf.Log.WithName("agreements-document-webhook")

// SetupDocumentWebhooksWithManager registers the Document webhooks.
func SetupDocumentWebhooksWithManager(mgr ctrl.Manager) error {
	documentLog.Info("Setting up agreements.miloapis.com document webhooks")
	return ctrl.NewWebhookManagedBy(mgr, &agreementsv1alpha1.Document{}).
		WithDefaulter(&DocumentMutator{}).
		WithValidator(&DocumentValidator{Reader: mgr.GetAPIReader()}).
		Complete()
}

// +kubebuilder:webhook:path=/mutate-agreements-miloapis-com-v1alpha1-document,mutating=true,failurePolicy=fail,sideEffects=None,groups=agreements.miloapis.com,resources=documents,verbs=create;update,versions=v1alpha1,name=mdocument.agreements.miloapis.com,admissionReviewVersions={v1,v1beta1},serviceName=milo-controller-manager,servicePort=9443,serviceNamespace=milo-system

// DocumentMutator sets the server-owned restricted field.
type DocumentMutator struct{}

var _ admission.Defaulter[*agreementsv1alpha1.Document] = &DocumentMutator{}

// Default sets spec.restricted: true exactly when appliesTo lists
// organizations, whatever the client sent.
func (m *DocumentMutator) Default(_ context.Context, doc *agreementsv1alpha1.Document) error {
	doc.Spec.Restricted = doc.Spec.AppliesTo != nil && len(doc.Spec.AppliesTo.Organizations) > 0
	return nil
}

// +kubebuilder:webhook:path=/validate-agreements-miloapis-com-v1alpha1-document,mutating=false,failurePolicy=fail,sideEffects=None,groups=agreements.miloapis.com,resources=documents,verbs=create;update;delete,versions=v1alpha1,name=vdocument.agreements.miloapis.com,admissionReviewVersions={v1,v1beta1},serviceName=milo-controller-manager,servicePort=9443,serviceNamespace=milo-system
// +kubebuilder:rbac:groups=agreements.miloapis.com,resources=documentrevisions,verbs=get;list

// DocumentValidator refuses customer-specific documents, which v1 doesn't
// support yet, and deleting a document that has revisions.
type DocumentValidator struct {
	// Reader reads from the API server, not a cache.
	Reader client.Reader
}

var _ admission.Validator[*agreementsv1alpha1.Document] = &DocumentValidator{}

func (v *DocumentValidator) ValidateCreate(_ context.Context, doc *agreementsv1alpha1.Document) (admission.Warnings, error) {
	return nil, validateReservedFields(doc)
}

func (v *DocumentValidator) ValidateUpdate(_ context.Context, _, doc *agreementsv1alpha1.Document) (admission.Warnings, error) {
	return nil, validateReservedFields(doc)
}

// ValidateDelete refuses deleting a document while any revision refers to
// it. Revisions can't be deleted, so a document with revisions stays.
func (v *DocumentValidator) ValidateDelete(ctx context.Context, doc *agreementsv1alpha1.Document) (admission.Warnings, error) {
	revisions, err := listRevisions(ctx, v.Reader, doc.Name)
	if err != nil {
		return nil, err
	}
	if len(revisions) > 0 {
		return nil, apierrors.NewForbidden(documentsGR, doc.Name, fmt.Errorf(
			"document %q has %d revision(s), such as %q; revisions are permanent records, so a document with revisions can't be deleted",
			doc.Name, len(revisions), revisions[0].Name))
	}
	return nil, nil
}

// validateReservedFields refuses the fields reserved for customer-specific
// agreements. Allowing them later only relaxes this check.
func validateReservedFields(doc *agreementsv1alpha1.Document) error {
	var errs field.ErrorList
	spec := field.NewPath("spec")
	if doc.Spec.AppliesTo != nil && len(doc.Spec.AppliesTo.Organizations) > 0 {
		errs = append(errs, field.Forbidden(spec.Child("appliesTo", "organizations"),
			"customer-specific agreements aren't supported yet; omit appliesTo so the document applies to every customer"))
	}
	if doc.Spec.Supersedes != nil {
		errs = append(errs, field.Forbidden(spec.Child("supersedes"),
			"customer-specific agreements aren't supported yet; omit supersedes"))
	}
	if len(errs) == 0 {
		return nil
	}
	return apierrors.NewInvalid(documentGK, doc.Name, errs)
}
