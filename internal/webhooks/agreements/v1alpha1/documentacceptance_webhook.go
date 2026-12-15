package v1alpha1

import (
	"context"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"go.miloapis.com/milo/internal/agreements"
	agreementsv1alpha1 "go.miloapis.com/milo/pkg/apis/agreements/v1alpha1"
	iamv1alpha1 "go.miloapis.com/milo/pkg/apis/iam/v1alpha1"
	resourcemanagerv1alpha1 "go.miloapis.com/milo/pkg/apis/resourcemanager/v1alpha1"
)

var documentAcceptanceLog = logf.Log.WithName("agreements-documentacceptance-webhook")

const (
	iamGroup             = "iam.miloapis.com"
	resourceManagerGroup = "resourcemanager.miloapis.com"
	membershipUserField  = "spec.userRef.name"
)

// SetupDocumentAcceptanceWebhooksWithManager registers the DocumentAcceptance
// webhooks. ownerRoleName and ownerRoleNamespace name the organization owner
// role, the only role whose holders may accept on an organization's behalf.
func SetupDocumentAcceptanceWebhooksWithManager(mgr ctrl.Manager, ownerRoleName, ownerRoleNamespace string) error {
	documentAcceptanceLog.Info("Setting up agreements.miloapis.com documentacceptance webhooks")
	return ctrl.NewWebhookManagedBy(mgr, &agreementsv1alpha1.DocumentAcceptance{}).
		WithDefaulter(&DocumentAcceptanceMutator{Reader: mgr.GetAPIReader(), Now: time.Now}).
		WithValidator(&DocumentAcceptanceValidator{
			Reader:             mgr.GetAPIReader(),
			Now:                time.Now,
			OwnerRoleName:      ownerRoleName,
			OwnerRoleNamespace: ownerRoleNamespace,
		}).
		Complete()
}

// +kubebuilder:webhook:path=/mutate-agreements-miloapis-com-v1alpha1-documentacceptance,mutating=true,failurePolicy=fail,sideEffects=None,groups=agreements.miloapis.com,resources=documentacceptances,verbs=create,versions=v1alpha1,name=mdocumentacceptance.agreements.miloapis.com,admissionReviewVersions={v1,v1beta1},serviceName=milo-controller-manager,servicePort=9443,serviceNamespace=milo-system

// DocumentAcceptanceMutator sets the fields only the server may set.
type DocumentAcceptanceMutator struct {
	// Reader reads from the API server, not a cache.
	Reader client.Reader
	// Now returns the current time.
	Now func() time.Time
}

var _ admission.Defaulter[*agreementsv1alpha1.DocumentAcceptance] = &DocumentAcceptanceMutator{}

// Default sets acceptedAt to the server's time, overwriting any client
// value. It fills accepterRef from the request when it is omitted, and the
// content hash from the revision when it is omitted. A client that sends the
// hash keeps it, so the validator can compare it with the revision.
func (m *DocumentAcceptanceMutator) Default(ctx context.Context, acc *agreementsv1alpha1.DocumentAcceptance) error {
	now := metav1.NewTime(m.Now().UTC().Truncate(time.Second))
	acc.Spec.AcceptedAt = &now

	if acc.Spec.AccepterRef == nil {
		req, err := admission.RequestFromContext(ctx)
		if err != nil {
			return apierrors.NewInternalError(fmt.Errorf("reading the admission request: %w", err))
		}
		if id := requestUserID(req); id != "" {
			acc.Spec.AccepterRef = &agreementsv1alpha1.AccepterReference{APIGroup: iamGroup, Kind: "User", Name: id}
		}
		// With no user ID, accepterRef stays empty and the CRD refuses the
		// acceptance as missing it.
	}

	if acc.Spec.DocumentRevisionRef.ContentHash == "" {
		rev := &agreementsv1alpha1.DocumentRevision{}
		err := m.Reader.Get(ctx, client.ObjectKey{Name: acc.Spec.DocumentRevisionRef.Name}, rev)
		switch {
		case err == nil:
			acc.Spec.DocumentRevisionRef.ContentHash = agreementsv1alpha1.ContentHash(rev.Spec.Content.Data)
		case apierrors.IsNotFound(err):
			// The validator refuses the missing revision.
		default:
			return apierrors.NewInternalError(fmt.Errorf("reading revision %q: %w", acc.Spec.DocumentRevisionRef.Name, err))
		}
	}
	return nil
}

// requestUserID returns the user an acceptance defaults to, the way Milo's
// owner rule picks the owner: the user in the path for a request in a user's
// context, and otherwise the caller's user ID.
func requestUserID(req admission.Request) string {
	extra := req.UserInfo.Extra
	group, kind, name := extra[iamv1alpha1.ParentAPIGroupExtraKey], extra[iamv1alpha1.ParentKindExtraKey], extra[iamv1alpha1.ParentNameExtraKey]
	if len(group) == 1 && group[0] == iamGroup && len(kind) == 1 && kind[0] == "User" && len(name) == 1 {
		return name[0]
	}
	return req.UserInfo.UID
}

// +kubebuilder:webhook:path=/validate-agreements-miloapis-com-v1alpha1-documentacceptance,mutating=false,failurePolicy=fail,sideEffects=None,groups=agreements.miloapis.com,resources=documentacceptances,verbs=create;delete,versions=v1alpha1,name=vdocumentacceptance.agreements.miloapis.com,admissionReviewVersions={v1,v1beta1},serviceName=milo-controller-manager,servicePort=9443,serviceNamespace=milo-system
// +kubebuilder:rbac:groups=iam.miloapis.com,resources=users,verbs=get
// +kubebuilder:rbac:groups=resourcemanager.miloapis.com,resources=organizations,verbs=get
// +kubebuilder:rbac:groups=resourcemanager.miloapis.com,resources=organizationmemberships,verbs=list

// DocumentAcceptanceValidator checks that an acceptance matches the revision
// it names and the people it names, and refuses every delete. Milo's owner
// rule separately ties accepterRef to the caller, and the CRD freezes the
// spec.
type DocumentAcceptanceValidator struct {
	// Reader reads from the API server, not a cache.
	Reader client.Reader
	// Now returns the current time.
	Now func() time.Time
	// OwnerRoleName and OwnerRoleNamespace name the organization owner role.
	// In the user and organization contexts, only a user whose membership
	// grants this role may accept on an organization's behalf.
	OwnerRoleName      string
	OwnerRoleNamespace string
}

var _ admission.Validator[*agreementsv1alpha1.DocumentAcceptance] = &DocumentAcceptanceValidator{}

func (v *DocumentAcceptanceValidator) ValidateCreate(ctx context.Context, acc *agreementsv1alpha1.DocumentAcceptance) (admission.Warnings, error) {
	spec := field.NewPath("spec")
	revPath := spec.Child("documentRevisionRef")
	invalid := func(errs field.ErrorList) error {
		return apierrors.NewInvalid(documentAcceptanceGK, acc.Name, errs)
	}

	if acc.Spec.AccepterRef == nil {
		// The mutator found no user to accept as. The CRD would refuse it
		// too; this message says why.
		return nil, invalid(field.ErrorList{field.Required(spec.Child("accepterRef"),
			"the request doesn't identify a user; set accepterRef, or create the acceptance in the user's context")})
	}

	// The name is fixed by the revision, subject, and accepter, so a second
	// acceptance for the same three fails with AlreadyExists.
	if want := agreementsv1alpha1.AcceptanceName(acc.Spec.DocumentRevisionRef.Name, acc.Spec.SubjectRef, acc.Spec.AccepterRef.Name); acc.Name != want {
		return nil, invalid(field.ErrorList{field.Invalid(field.NewPath("metadata", "name"), acc.Name, fmt.Sprintf(
			"must be %q: the revision name, a dash, and the first 10 hexadecimal characters of "+
				"sha256(\"<subject apiGroup>/<subject kind>/<subject name>/<accepter name>\")", want))})
	}

	rev := &agreementsv1alpha1.DocumentRevision{}
	if err := v.Reader.Get(ctx, client.ObjectKey{Name: acc.Spec.DocumentRevisionRef.Name}, rev); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, invalid(field.ErrorList{field.NotFound(revPath.Child("name"), acc.Spec.DocumentRevisionRef.Name)})
		}
		return nil, apierrors.NewInternalError(fmt.Errorf("reading revision %q: %w", acc.Spec.DocumentRevisionRef.Name, err))
	}

	var errs field.ErrorList
	if acc.Spec.DocumentRevisionRef.Version != rev.Spec.Version {
		errs = append(errs, field.Invalid(revPath.Child("version"), acc.Spec.DocumentRevisionRef.Version,
			fmt.Sprintf("revision %q is version %s", rev.Name, rev.Spec.Version)))
	}
	if want := agreementsv1alpha1.ContentHash(rev.Spec.Content.Data); acc.Spec.DocumentRevisionRef.ContentHash != want {
		errs = append(errs, field.Invalid(revPath.Child("contentHash"), acc.Spec.DocumentRevisionRef.ContentHash,
			fmt.Sprintf("doesn't match the text of revision %q, whose hash is %s; show the user the revision's current text and send its hash", rev.Name, want)))
	}
	if !expectsSubject(rev, acc.Spec.SubjectRef) {
		errs = append(errs, field.NotSupported(spec.Child("subjectRef"), acc.Spec.SubjectRef.APIGroup+"/"+acc.Spec.SubjectRef.Kind, subjectKinds(rev)))
	}
	if !expectsAccepter(rev, *acc.Spec.AccepterRef) {
		errs = append(errs, field.NotSupported(spec.Child("accepterRef"), acc.Spec.AccepterRef.APIGroup+"/"+acc.Spec.AccepterRef.Kind, accepterKinds(rev)))
	}
	if len(errs) > 0 {
		return nil, invalid(errs)
	}

	if err := v.validateRevisionIsAcceptable(ctx, acc.Name, rev, revPath); err != nil {
		return nil, err
	}

	req, err := admission.RequestFromContext(ctx)
	if err != nil {
		return nil, apierrors.NewInternalError(fmt.Errorf("reading the admission request: %w", err))
	}
	errs, err = v.validatePeople(ctx, acc.Spec.SubjectRef, *acc.Spec.AccepterRef, isPlatformContext(req), spec)
	if err != nil {
		return nil, err
	}
	if len(errs) > 0 {
		return nil, invalid(errs)
	}
	return nil, nil
}

// validateRevisionIsAcceptable refuses a revision older than the one in
// effect. The current revision and scheduled later ones can be accepted, so
// users can accept new terms before they take effect.
func (v *DocumentAcceptanceValidator) validateRevisionIsAcceptable(ctx context.Context, name string, rev *agreementsv1alpha1.DocumentRevision, revPath *field.Path) error {
	revisions, err := listRevisions(ctx, v.Reader, rev.Spec.DocumentRef.Name)
	if err != nil {
		return err
	}
	current, err := agreements.CurrentRevision(revisions, v.Now())
	if err != nil {
		return apierrors.NewInternalError(fmt.Errorf("finding the current revision of document %q: %w", rev.Spec.DocumentRef.Name, err))
	}
	if current == nil {
		return nil
	}
	cmp, err := agreements.CompareVersions(rev.Spec.Version, current.Spec.Version)
	if err != nil {
		return apierrors.NewInternalError(fmt.Errorf("comparing revision versions: %w", err))
	}
	if cmp < 0 {
		return apierrors.NewInvalid(documentAcceptanceGK, name, field.ErrorList{field.Invalid(revPath.Child("name"), rev.Name, fmt.Sprintf(
			"revision %s of document %q is outdated; accept the current revision %q (%s) instead",
			rev.Spec.Version, rev.Spec.DocumentRef.Name, current.Name, current.Spec.Version))})
	}
	return nil
}

// validatePeople checks that the subject and accepter exist, and that a user
// accepting for an organization owns it.
//
// A platform-context caller, such as a service recording a customer's
// acceptance at onboarding, may name any existing user as the accepter: the
// user may not have joined the organization yet, and only callers granted
// create in the platform context get this far.
func (v *DocumentAcceptanceValidator) validatePeople(ctx context.Context, subject agreementsv1alpha1.SubjectReference, accepter agreementsv1alpha1.AccepterReference, platform bool, spec *field.Path) (field.ErrorList, error) {
	var errs field.ErrorList

	user := &iamv1alpha1.User{}
	if err := v.Reader.Get(ctx, client.ObjectKey{Name: accepter.Name}, user); err != nil {
		if !apierrors.IsNotFound(err) {
			return nil, apierrors.NewInternalError(fmt.Errorf("reading user %q: %w", accepter.Name, err))
		}
		errs = append(errs, field.NotFound(spec.Child("accepterRef", "name"), accepter.Name))
	}

	switch {
	case subject.APIGroup == iamGroup && subject.Kind == "User":
		// The CRD requires a User subject to be the accepter, checked above.
		if subject.Name != accepter.Name {
			errs = append(errs, field.Invalid(spec.Child("subjectRef", "name"), subject.Name, "a user can accept only on their own behalf"))
		}
	case subject.APIGroup == resourceManagerGroup && subject.Kind == "Organization":
		org := &resourcemanagerv1alpha1.Organization{}
		if err := v.Reader.Get(ctx, client.ObjectKey{Name: subject.Name}, org); err != nil {
			if !apierrors.IsNotFound(err) {
				return nil, apierrors.NewInternalError(fmt.Errorf("reading organization %q: %w", subject.Name, err))
			}
			errs = append(errs, field.NotFound(spec.Child("subjectRef", "name"), subject.Name))
			break
		}
		if platform {
			break
		}
		member, owner, err := v.membership(ctx, subject.Name, accepter.Name)
		if err != nil {
			return nil, err
		}
		switch {
		case !member:
			errs = append(errs, field.Forbidden(spec.Child("accepterRef", "name"), fmt.Sprintf(
				"user %q isn't a member of organization %q, so can't accept on its behalf; an owner of the organization must accept", accepter.Name, subject.Name)))
		case !owner:
			errs = append(errs, field.Forbidden(spec.Child("accepterRef", "name"), fmt.Sprintf(
				"user %q is a member of organization %q but doesn't hold its owner role (%s/%s), so can't accept on its behalf; ask an owner of the organization to accept",
				accepter.Name, subject.Name, v.OwnerRoleNamespace, v.OwnerRoleName)))
		}
	}
	return errs, nil
}

// membership reports whether the user is a member of the organization, and
// whether a membership grants the organization owner role.
func (v *DocumentAcceptanceValidator) membership(ctx context.Context, organization, user string) (member, owner bool, err error) {
	if v.OwnerRoleName == "" || v.OwnerRoleNamespace == "" {
		return false, false, apierrors.NewInternalError(fmt.Errorf("the organization owner role isn't configured, so acceptances for organizations can't be checked"))
	}
	memberships := &resourcemanagerv1alpha1.OrganizationMembershipList{}
	if err := v.Reader.List(ctx, memberships,
		client.InNamespace("organization-"+organization),
		client.MatchingFields{membershipUserField: user},
	); err != nil {
		return false, false, apierrors.NewInternalError(fmt.Errorf("listing memberships of organization %q: %w", organization, err))
	}
	for _, m := range memberships.Items {
		if m.Spec.OrganizationRef.Name != organization || m.Spec.UserRef.Name != user || m.DeletionTimestamp != nil {
			continue
		}
		member = true
		for _, role := range m.Spec.Roles {
			// An empty role namespace means the membership's own namespace.
			ns := role.Namespace
			if ns == "" {
				ns = m.Namespace
			}
			if role.Name == v.OwnerRoleName && ns == v.OwnerRoleNamespace {
				return true, true, nil
			}
		}
	}
	return member, false, nil
}

// isPlatformContext reports whether the request was made in the platform
// context rather than in a user's or an organization's context.
func isPlatformContext(req admission.Request) bool {
	return len(req.UserInfo.Extra[iamv1alpha1.ParentKindExtraKey]) == 0
}

// ValidateUpdate has nothing to check: the CRD refuses any change to spec.
func (v *DocumentAcceptanceValidator) ValidateUpdate(context.Context, *agreementsv1alpha1.DocumentAcceptance, *agreementsv1alpha1.DocumentAcceptance) (admission.Warnings, error) {
	return nil, nil
}

// ValidateDelete refuses every delete: an acceptance is a permanent record.
func (v *DocumentAcceptanceValidator) ValidateDelete(_ context.Context, acc *agreementsv1alpha1.DocumentAcceptance) (admission.Warnings, error) {
	return nil, apierrors.NewForbidden(documentAcceptancesGR, acc.Name, fmt.Errorf(
		"acceptances are permanent records and can't be deleted"))
}

func expectsSubject(rev *agreementsv1alpha1.DocumentRevision, s agreementsv1alpha1.SubjectReference) bool {
	for _, k := range rev.Spec.ExpectedSubjectKinds {
		if k.APIGroup == s.APIGroup && k.Kind == s.Kind {
			return true
		}
	}
	return false
}

func expectsAccepter(rev *agreementsv1alpha1.DocumentRevision, a agreementsv1alpha1.AccepterReference) bool {
	for _, k := range rev.Spec.ExpectedAccepterKinds {
		if k.APIGroup == a.APIGroup && k.Kind == a.Kind {
			return true
		}
	}
	return false
}

func subjectKinds(rev *agreementsv1alpha1.DocumentRevision) []string {
	kinds := make([]string, 0, len(rev.Spec.ExpectedSubjectKinds))
	for _, k := range rev.Spec.ExpectedSubjectKinds {
		kinds = append(kinds, k.APIGroup+"/"+k.Kind)
	}
	return kinds
}

func accepterKinds(rev *agreementsv1alpha1.DocumentRevision) []string {
	kinds := make([]string, 0, len(rev.Spec.ExpectedAccepterKinds))
	for _, k := range rev.Spec.ExpectedAccepterKinds {
		kinds = append(kinds, k.APIGroup+"/"+k.Kind)
	}
	return kinds
}
