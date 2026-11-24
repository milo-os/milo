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

	"go.miloapis.com/milo/internal/agreements"
	agreementsv1alpha1 "go.miloapis.com/milo/pkg/apis/agreements/v1alpha1"
)

var documentRevisionLog = logf.Log.WithName("agreements-documentrevision-webhook")

// maxRevisionNameLength leaves room in the 253-character object name limit
// for the dash and 10 hash characters every acceptance name adds.
const maxRevisionNameLength = 253 - 11

// SetupDocumentRevisionWebhooksWithManager registers the DocumentRevision
// webhooks.
func SetupDocumentRevisionWebhooksWithManager(mgr ctrl.Manager) error {
	documentRevisionLog.Info("Setting up agreements.miloapis.com documentrevision webhooks")
	return ctrl.NewWebhookManagedBy(mgr, &agreementsv1alpha1.DocumentRevision{}).
		WithDefaulter(&DocumentRevisionMutator{Reader: mgr.GetAPIReader()}).
		WithValidator(&DocumentRevisionValidator{Reader: mgr.GetAPIReader()}).
		Complete()
}

// +kubebuilder:webhook:path=/mutate-agreements-miloapis-com-v1alpha1-documentrevision,mutating=true,failurePolicy=fail,sideEffects=None,groups=agreements.miloapis.com,resources=documentrevisions,verbs=create,versions=v1alpha1,name=mdocumentrevision.agreements.miloapis.com,admissionReviewVersions={v1,v1beta1},serviceName=milo-controller-manager,servicePort=9443,serviceNamespace=milo-system
// +kubebuilder:rbac:groups=agreements.miloapis.com,resources=documents,verbs=get

// DocumentRevisionMutator copies restricted from the revision's Document.
type DocumentRevisionMutator struct {
	// Reader reads from the API server, not a cache.
	Reader client.Reader
}

var _ admission.Defaulter[*agreementsv1alpha1.DocumentRevision] = &DocumentRevisionMutator{}

// Default sets spec.restricted from the Document, whatever the client sent.
// When the Document doesn't exist, the validator refuses the revision.
func (m *DocumentRevisionMutator) Default(ctx context.Context, rev *agreementsv1alpha1.DocumentRevision) error {
	doc := &agreementsv1alpha1.Document{}
	if err := m.Reader.Get(ctx, client.ObjectKey{Name: rev.Spec.DocumentRef.Name}, doc); err != nil {
		if apierrors.IsNotFound(err) {
			rev.Spec.Restricted = false
			return nil
		}
		return apierrors.NewInternalError(fmt.Errorf("reading document %q: %w", rev.Spec.DocumentRef.Name, err))
	}
	rev.Spec.Restricted = doc.Spec.Restricted
	return nil
}

// +kubebuilder:webhook:path=/validate-agreements-miloapis-com-v1alpha1-documentrevision,mutating=false,failurePolicy=fail,sideEffects=None,groups=agreements.miloapis.com,resources=documentrevisions,verbs=create;delete,versions=v1alpha1,name=vdocumentrevision.agreements.miloapis.com,admissionReviewVersions={v1,v1beta1},serviceName=milo-controller-manager,servicePort=9443,serviceNamespace=milo-system

// DocumentRevisionValidator checks that a new revision belongs to an
// existing document and raises its version, and refuses every delete. The
// CRD freezes the revision's spec.
type DocumentRevisionValidator struct {
	// Reader reads from the API server, not a cache.
	Reader client.Reader
}

var _ admission.Validator[*agreementsv1alpha1.DocumentRevision] = &DocumentRevisionValidator{}

func (v *DocumentRevisionValidator) ValidateCreate(ctx context.Context, rev *agreementsv1alpha1.DocumentRevision) (admission.Warnings, error) {
	var errs field.ErrorList
	spec := field.NewPath("spec")

	if len(rev.Name) > maxRevisionNameLength {
		errs = append(errs, field.TooLong(field.NewPath("metadata", "name"), rev.Name, maxRevisionNameLength))
	}

	doc := &agreementsv1alpha1.Document{}
	if err := v.Reader.Get(ctx, client.ObjectKey{Name: rev.Spec.DocumentRef.Name}, doc); err != nil {
		if !apierrors.IsNotFound(err) {
			return nil, apierrors.NewInternalError(fmt.Errorf("reading document %q: %w", rev.Spec.DocumentRef.Name, err))
		}
		errs = append(errs, field.NotFound(spec.Child("documentRef", "name"), rev.Spec.DocumentRef.Name))
		return nil, apierrors.NewInvalid(documentRevisionGK, rev.Name, errs)
	}

	existing, err := listRevisions(ctx, v.Reader, doc.Name)
	if err != nil {
		return nil, err
	}
	highest, err := agreements.HighestRevision(existing)
	if err != nil {
		return nil, apierrors.NewInternalError(fmt.Errorf("comparing revisions of document %q: %w", doc.Name, err))
	}
	if highest != nil {
		cmp, err := agreements.CompareVersions(rev.Spec.Version, highest.Spec.Version)
		if err != nil {
			errs = append(errs, field.Invalid(spec.Child("version"), rev.Spec.Version, err.Error()))
		} else if cmp <= 0 {
			errs = append(errs, field.Invalid(spec.Child("version"), rev.Spec.Version, fmt.Sprintf(
				"must be higher than %s, the highest version of document %q (revision %q)",
				highest.Spec.Version, doc.Name, highest.Name)))
		}
	}

	if len(errs) == 0 {
		return nil, nil
	}
	return nil, apierrors.NewInvalid(documentRevisionGK, rev.Name, errs)
}

// ValidateUpdate has nothing to check: the CRD refuses any change to spec.
func (v *DocumentRevisionValidator) ValidateUpdate(context.Context, *agreementsv1alpha1.DocumentRevision, *agreementsv1alpha1.DocumentRevision) (admission.Warnings, error) {
	return nil, nil
}

// ValidateDelete refuses every delete: a revision is the record of what
// users accepted.
func (v *DocumentRevisionValidator) ValidateDelete(_ context.Context, rev *agreementsv1alpha1.DocumentRevision) (admission.Warnings, error) {
	return nil, apierrors.NewForbidden(documentRevisionsGR, rev.Name, fmt.Errorf(
		"revisions are permanent records of what users accepted and can't be deleted; publish a new revision instead"))
}
