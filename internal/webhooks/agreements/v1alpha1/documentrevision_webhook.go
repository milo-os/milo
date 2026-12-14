package v1alpha1

import (
	"context"
	"fmt"
	"time"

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

// DocumentRevisionValidator checks that a new revision is named for its
// document and version, belongs to an existing document, and raises its
// version, and refuses every delete. The CRD freezes the revision's spec and
// repeats the name rule.
//
// The name rule is what makes publishing atomic. Two publishes of the same
// version can both pass the version check, which reads a list that doesn't
// yet hold the other, but both must use the same name, so the API server
// stores one and answers the other with AlreadyExists.
type DocumentRevisionValidator struct {
	// Reader reads from the API server, not a cache.
	Reader client.Reader
}

var _ admission.Validator[*agreementsv1alpha1.DocumentRevision] = &DocumentRevisionValidator{}

func (v *DocumentRevisionValidator) ValidateCreate(ctx context.Context, rev *agreementsv1alpha1.DocumentRevision) (admission.Warnings, error) {
	var errs field.ErrorList
	spec := field.NewPath("spec")

	namePath := field.NewPath("metadata", "name")
	want := agreementsv1alpha1.RevisionName(rev.Spec.DocumentRef.Name, rev.Spec.Version)
	switch {
	case rev.GenerateName != "":
		errs = append(errs, field.Forbidden(field.NewPath("metadata", "generateName"), fmt.Sprintf(
			"a revision's name is fixed by its document and version; leave generateName unset and set metadata.name to %q", want)))
	case rev.Name != want:
		errs = append(errs, field.Invalid(namePath, rev.Name, fmt.Sprintf(
			"must be %q: the document name, a dash, and the version with its dots replaced by dashes", want)))
	}
	if len(rev.Name) > maxRevisionNameLength {
		errs = append(errs, field.TooLong(namePath, rev.Name, maxRevisionNameLength))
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
	// Compare with every stored revision rather than through HighestRevision,
	// so two revisions of one version left by older data can't block
	// publishing a higher version.
	var highest *agreementsv1alpha1.DocumentRevision
	for i := range existing {
		cmp, err := agreements.CompareVersions(rev.Spec.Version, existing[i].Spec.Version)
		if err != nil {
			return nil, invalidOrInternal(rev, spec.Child("version"), err, errs)
		}
		if cmp <= 0 {
			if highest == nil {
				highest = &existing[i]
			} else if c, _ := agreements.CompareVersions(existing[i].Spec.Version, highest.Spec.Version); c > 0 {
				highest = &existing[i]
			}
		}
	}
	if highest != nil {
		errs = append(errs, field.Invalid(spec.Child("version"), rev.Spec.Version, fmt.Sprintf(
			"must be higher than %s, the highest version of document %q (revision %q)",
			highest.Spec.Version, doc.Name, highest.Name)))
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

// ValidateDelete refuses every delete. A revision is the record of the text
// users saw and accepted, and acceptances name it. Allowing a delete only
// while no acceptance names it can't be made safe in admission: an
// acceptance created at the same moment would pass its own check and then
// point at nothing. A mistaken revision is replaced, not removed, by
// publishing a higher version whose effectiveDate is no later than its own.
func (v *DocumentRevisionValidator) ValidateDelete(_ context.Context, rev *agreementsv1alpha1.DocumentRevision) (admission.Warnings, error) {
	return nil, apierrors.NewForbidden(documentRevisionsGR, rev.Name, fmt.Errorf(
		"revisions are permanent records of what users accepted and can't be deleted; to replace this one, publish a higher version whose effectiveDate is no later than %s", rev.Spec.EffectiveDate.UTC().Format(time.RFC3339)))
}

// invalidOrInternal reports a version that can't be compared. The new
// revision's version comes from the client, so a parse error there is the
// client's; a stored revision that can't be parsed is the server's.
func invalidOrInternal(rev *agreementsv1alpha1.DocumentRevision, path *field.Path, err error, errs field.ErrorList) error {
	if _, perr := agreements.ParseVersion(rev.Spec.Version); perr != nil {
		return apierrors.NewInvalid(documentRevisionGK, rev.Name, append(errs, field.Invalid(path, rev.Spec.Version, perr.Error())))
	}
	return apierrors.NewInternalError(fmt.Errorf("comparing versions of document %q: %w", rev.Spec.DocumentRef.Name, err))
}
