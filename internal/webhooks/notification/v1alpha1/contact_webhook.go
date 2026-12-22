package v1alpha1

import (
	"context"
	"fmt"
	"net/mail"
	"reflect"
	"slices"

	notificationv1alpha1 "go.miloapis.com/milo/pkg/apis/notification/v1alpha1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"go.miloapis.com/milo/internal/emailaddress"
	iamv1alpha1 "go.miloapis.com/milo/pkg/apis/iam/v1alpha1"
	resourcemanagerv1alpha1 "go.miloapis.com/milo/pkg/apis/resourcemanager/v1alpha1"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

var contactLog = logf.Log.WithName("contact-resource")
var acceptedResourceManagerKinds = []string{"Organization", "Project"}
var acceptedAPIGroups = []string{"iam.miloapis.com", "resourcemanager.miloapis.com"}

const contactSpecKey = "contactSpecKey"
const contactEmailKey = "contactEmailKey"

// buildContactSpecKey returns the composite key used for indexing contact spec (subjectRef + normalized email)
func buildContactSpecKey(contact notificationv1alpha1.Contact) string {
	email := emailaddress.Normalize(contact.Spec.Email)
	if contact.Spec.SubjectRef == nil {
		// Newsletter Contact
		return fmt.Sprintf("%s|%s", email, contact.Namespace)
	}
	// Contact with a related subject
	sr := contact.Spec.SubjectRef
	return fmt.Sprintf("%s|%s|%s|%s|%s|%s",
		sr.APIGroup, sr.Kind, sr.Name, sr.Namespace, email, contact.Namespace)
}

// indexContactByEmail indexes a Contact by its normalized email.
func indexContactByEmail(obj client.Object) []string {
	return []string{emailaddress.Normalize(obj.(*notificationv1alpha1.Contact).Spec.Email)}
}

// SetupContactWebhooksWithManager sets up the webhooks for the Contact resource.
func SetupContactWebhooksWithManager(mgr ctrl.Manager) error {
	contactLog.Info("Setting up notification.miloapis.com contact webhooks")

	// Composite index for contact spec (subjectRef + email)
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &notificationv1alpha1.Contact{}, contactSpecKey, func(rawObj client.Object) []string {
		contact := rawObj.(*notificationv1alpha1.Contact)
		return []string{buildContactSpecKey(*contact)}
	}); err != nil {
		return fmt.Errorf("failed to index contactSpecKey: %w", err)
	}

	// Index for contact email
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &notificationv1alpha1.Contact{}, contactEmailKey, indexContactByEmail); err != nil {
		return fmt.Errorf("failed to index contactEmailKey: %w", err)
	}

	return ctrl.NewWebhookManagedBy(mgr, &notificationv1alpha1.Contact{}).
		WithDefaulter(&ContactMutator{
			userReader: mgr.GetAPIReader(),
			scheme:     mgr.GetScheme(),
		}).
		WithValidator(&ContactValidator{
			Client:     mgr.GetClient(),
			UserReader: mgr.GetAPIReader(),
		}).
		Complete()
}

// +kubebuilder:webhook:path=/mutate-notification-miloapis-com-v1alpha1-contact,mutating=true,failurePolicy=fail,sideEffects=None,groups=notification.miloapis.com,resources=contacts,verbs=create,versions=v1alpha1,name=mcontact.notification.miloapis.com,admissionReviewVersions={v1,v1beta1},serviceName=milo-controller-manager,servicePort=9443,serviceNamespace=milo-system

// ContactMutator sets default values on Contact resources.
type ContactMutator struct {
	// userReader reads Users from the API server, not the cache; see ContactValidator.UserReader.
	userReader client.Reader
	scheme     *runtime.Scheme
}

func (m *ContactMutator) Default(ctx context.Context, contact *notificationv1alpha1.Contact) error {
	contactLog.Info("Defaulting Contact", "name", contact.Name)

	if contact.Spec.SubjectRef != nil {
		if contact.Spec.SubjectRef.APIGroup == "iam.miloapis.com" {
			if contact.Spec.SubjectRef.Kind == "User" {
				// Set the owner reference so the Contact is garbage collected when the User is deleted.
				user := &iamv1alpha1.User{}
				if err := m.userReader.Get(ctx, client.ObjectKey{Name: contact.Spec.SubjectRef.Name}, user); err != nil {
					if errors.IsNotFound(err) {
						// The validator runs next and reports the missing User on its field
						return nil
					}
					return errors.NewInternalError(fmt.Errorf("failed to fetch referenced User while setting owner reference for contact, %w", err))
				}
				if err := controllerutil.SetOwnerReference(user, contact, m.scheme); err != nil {
					return errors.NewInternalError(fmt.Errorf("failed to set owner reference for contact: %w", err))
				}
			}
		}
	}
	return nil
}

// +kubebuilder:webhook:path=/validate-notification-miloapis-com-v1alpha1-contact,mutating=false,failurePolicy=fail,sideEffects=None,groups=notification.miloapis.com,resources=contacts,verbs=create;update,versions=v1alpha1,name=vcontact.notification.miloapis.com,admissionReviewVersions={v1,v1beta1},serviceName=milo-controller-manager,servicePort=9443,serviceNamespace=milo-system

type ContactValidator struct {
	Client client.Client
	// UserReader reads Users from the API server, not the cache. The user-contact controller writes a User's new
	// address to its Contact as soon as its own cache has it, and a webhook replica whose cache lags would refuse that.
	UserReader client.Reader
}

// validateUserSubject checks that the User a Contact names exists and has the Contact's address. It returns a field
// error for a Contact to refuse, and an error when the User cannot be read.
func (v *ContactValidator) validateUserSubject(ctx context.Context, contact *notificationv1alpha1.Contact) (*field.Error, error) {
	user := &iamv1alpha1.User{}
	if err := v.UserReader.Get(ctx, client.ObjectKey{Name: contact.Spec.SubjectRef.Name}, user); err != nil {
		if errors.IsNotFound(err) {
			return field.NotFound(field.NewPath("spec", "subject", "name"), contact.Spec.SubjectRef.Name), nil
		}
		return nil, errors.NewInternalError(fmt.Errorf("failed to get user: %w", err))
	}
	if !emailaddress.Same(contact.Spec.Email, user.Spec.Email) {
		// The caller may not be allowed to read the User, so the message leaves out its address
		return field.Invalid(field.NewPath("spec", "email"), contact.Spec.Email, "must be the address of the User this Contact names"), nil
	}
	return nil, nil
}

func (v *ContactValidator) ValidateCreate(ctx context.Context, contact *notificationv1alpha1.Contact) (admission.Warnings, error) {
	errs := field.ErrorList{}
	contactLog.Info("Validating Contact", "name", contact.Name)

	// Validate Email format
	if _, err := mail.ParseAddress(contact.Spec.Email); err != nil {
		errs = append(errs, field.Invalid(field.NewPath("spec", "email"), contact.Spec.Email, fmt.Sprintf("invalid email address: %v", err)))
	}

	// Validate that a contact with the same email does not already exist in any namespace
	var existingByEmail notificationv1alpha1.ContactList
	if err := v.Client.List(ctx, &existingByEmail,
		client.MatchingFields{contactEmailKey: emailaddress.Normalize(contact.Spec.Email)}); err != nil {
		return nil, errors.NewInternalError(fmt.Errorf("failed to list contacts by email: %w", err))
	}
	if len(existingByEmail.Items) > 0 {
		dup := field.Duplicate(field.NewPath("spec", "email"), contact.Spec.Email)
		dup.Detail = fmt.Sprintf("a Contact named %s already has this email in the cluster", existingByEmail.Items[0].Name)
		errs = append(errs, dup)
	}

	// Validate that a contact with the same subject and email does not already exist
	var existing notificationv1alpha1.ContactList
	if err := v.Client.List(ctx, &existing,
		client.MatchingFields{contactSpecKey: buildContactSpecKey(*contact)}); err != nil {
		return nil, errors.NewInternalError(fmt.Errorf("failed to list contacts: %w", err))
	}
	if len(existing.Items) > 0 {
		dup := field.Duplicate(field.NewPath("spec"), contact.Spec)
		dup.Detail = fmt.Sprintf("a Contact named %s already has this subject and email in the same Contact cluster", existing.Items[0].Name)
		errs = append(errs, dup)
	}

	// If no subject reference is provided, we are in presense of a Contact with no related subject
	// It could be a Newsletter Contact, for example
	if contact.Spec.SubjectRef == nil {
		return nil, contactValidationResult(errs, contact)
	}

	// If here, we have a Contact with a related subject reference

	// Validate IAM API Group & Kind
	if contact.Spec.SubjectRef.APIGroup == "iam.miloapis.com" {
		// Validate Kind
		if contact.Spec.SubjectRef.Kind != "User" {
			errs = append(errs, field.Invalid(field.NewPath("spec", "subjectRef", "kind"), contact.Spec.SubjectRef.Kind, "kind must be User for iam.miloapis.com API group"))
		}
	}
	// Validate ResourceManager API Group & Kind
	if contact.Spec.SubjectRef.APIGroup == "resourcemanager.miloapis.com" {
		// Validate Kind
		if !slices.Contains(acceptedResourceManagerKinds, contact.Spec.SubjectRef.Kind) {
			errs = append(errs, field.Invalid(field.NewPath("spec", "subjectRef", "kind"), contact.Spec.SubjectRef.Kind, "kind must be one of Organization or Project for resourcemanager.miloapis.com API group"))
		}
	}
	// Validate API group (in case we add support for other API groups in the future)
	if !slices.Contains(acceptedAPIGroups, contact.Spec.SubjectRef.APIGroup) {
		errs = append(errs, field.Invalid(field.NewPath("spec", "subjectRef", "apiGroup"), contact.Spec.SubjectRef.APIGroup, "apiGroup must be one of iam.miloapis.com or resourcemanager.miloapis.com"))
	}

	// Validate User reference
	if contact.Spec.SubjectRef.Kind == "User" {
		// Validate Namespace
		if contact.Spec.SubjectRef.Namespace != "" {
			errs = append(errs, field.Invalid(field.NewPath("spec", "subjectRef", "namespace"), contact.Spec.SubjectRef.Namespace, "namespace must be empty for User"))
		}
		// If errs here, we cannot validate if the User exists
		if err := contactValidationResult(errs, contact); err != nil {
			return nil, err
		}
		// Validate User exists and has this address
		fieldErr, err := v.validateUserSubject(ctx, contact)
		if err != nil {
			return nil, err
		}
		if fieldErr != nil {
			errs = append(errs, fieldErr)
		}
	}

	// Validate Organization reference
	if contact.Spec.SubjectRef.Kind == "Organization" {
		expectedOrganizationNamespace := fmt.Sprintf("organization-%s", contact.Spec.SubjectRef.Name)
		if expectedOrganizationNamespace != contact.Namespace {
			errs = append(errs, field.Invalid(field.NewPath("spec", "subjectRef", "namespace"), contact.Spec.SubjectRef.Namespace, "namespace must be the same as the referenced organization namespace"))
		}
		if contact.Spec.SubjectRef.Namespace != expectedOrganizationNamespace {
			errs = append(errs, field.Invalid(field.NewPath("spec", "subjectRef", "namespace"), contact.Spec.SubjectRef.Namespace, "namespace must be the organization namespace (organization-<organization-name>)"))
		}
		// Validate Organization exists
		organization := &resourcemanagerv1alpha1.Organization{}
		if err := v.Client.Get(ctx, client.ObjectKey{Name: contact.Spec.SubjectRef.Name}, organization); err != nil {
			if errors.IsNotFound(err) {
				errs = append(errs, field.NotFound(field.NewPath("spec", "subjectRef", "name"), contact.Spec.SubjectRef.Name))
			} else {
				return nil, errors.NewInternalError(fmt.Errorf("failed to get organization: %w", err))
			}
		}
	}

	// Validate Project reference
	if contact.Spec.SubjectRef.Kind == "Project" {
		// Validate Project exists
		project := &resourcemanagerv1alpha1.Project{}
		if err := v.Client.Get(ctx, client.ObjectKey{Name: contact.Spec.SubjectRef.Name}, project); err != nil {
			if errors.IsNotFound(err) {
				errs = append(errs, field.NotFound(field.NewPath("spec", "subjectRef", "name"), contact.Spec.SubjectRef.Name))
				return nil, contactValidationResult(errs, contact)
			} else {
				return nil, errors.NewInternalError(fmt.Errorf("failed to get project: %w", err))
			}
		}
		expectedProjectNamespace := fmt.Sprintf("organization-%s", project.Spec.OwnerRef.Name)
		if expectedProjectNamespace != contact.Namespace {
			errs = append(errs, field.Invalid(field.NewPath("spec", "subjectRef", "namespace"), contact.Spec.SubjectRef.Namespace, "namespace must be the same as the referenced project owner's namespace"))
		}
		// Validate Namespace
		if contact.Spec.SubjectRef.Namespace != expectedProjectNamespace {
			errs = append(errs, field.Invalid(field.NewPath("spec", "subjectRef", "namespace"), contact.Spec.SubjectRef.Namespace, "namespace must be the project owner's namespace (organization-<organization-name>)"))
			return nil, contactValidationResult(errs, contact)
		}
	}

	return nil, contactValidationResult(errs, contact)
}

// contactValidationResult returns an error if there are any errors in the error list
func contactValidationResult(errs field.ErrorList, contact *notificationv1alpha1.Contact) error {
	if len(errs) > 0 {
		return errors.NewInvalid(notificationv1alpha1.SchemeGroupVersion.WithKind("Contact").GroupKind(), contact.Name, errs)
	}
	return nil
}

// ValidateDelete implements webhook.Validator so a webhook will be registered for the type
func (v *ContactValidator) ValidateDelete(ctx context.Context, obj *notificationv1alpha1.Contact) (admission.Warnings, error) {
	return nil, nil
}

// ValidateUpdate implements webhook.Validator so a webhook will be registered for the type
func (v *ContactValidator) ValidateUpdate(ctx context.Context, contactOld, contactNew *notificationv1alpha1.Contact) (admission.Warnings, error) {
	errs := field.ErrorList{}

	// If the SubjectRef changed, reject the update.
	if !reflect.DeepEqual(contactNew.Spec.SubjectRef, contactOld.Spec.SubjectRef) {
		// Allow updating SubjectRef only if it was previously nil (e.g., user claiming a newsletter contact)
		// Or if it is being set to nil (e.g., controller cleaning up a dangling reference to a deleted user)
		if contactOld.Spec.SubjectRef != nil && contactNew.Spec.SubjectRef != nil {
			errs = append(errs, field.Invalid(field.NewPath("spec", "subjectRef"), contactNew.Spec.SubjectRef, "subjectRef is immutable once set"))
		}
	}

	// The checks against other objects run only when this update could break them. A Contact that already breaks one,
	// from before the check existed, must stay updatable: finalizers, names, clearing the subject.
	addressChanged := !emailaddress.Same(contactNew.Spec.Email, contactOld.Spec.Email)
	subjectSet := contactOld.Spec.SubjectRef == nil && contactNew.Spec.SubjectRef != nil

	// Validate Email format
	if contactNew.Spec.Email != contactOld.Spec.Email {
		if _, err := mail.ParseAddress(contactNew.Spec.Email); err != nil {
			errs = append(errs, field.Invalid(field.NewPath("spec", "email"), contactNew.Spec.Email, fmt.Sprintf("invalid email address: %v", err)))
		}
	}

	if addressChanged {
		// Validate that another contact (different object) with the same email does not already exist in any namespace
		var existingByEmail notificationv1alpha1.ContactList
		if err := v.Client.List(ctx, &existingByEmail,
			client.MatchingFields{contactEmailKey: emailaddress.Normalize(contactNew.Spec.Email)}); err != nil {
			return nil, errors.NewInternalError(fmt.Errorf("failed to list contacts by email: %w", err))
		}
		for _, c := range existingByEmail.Items {
			if c.Name == contactNew.Name && c.Namespace == contactNew.Namespace {
				continue // skip the object being updated
			}
			dup := field.Duplicate(field.NewPath("spec", "email"), contactNew.Spec.Email)
			dup.Detail = fmt.Sprintf("a Contact named %s already has this email in the same Contact cluster", c.Name)
			errs = append(errs, dup)
			break
		}
	}

	if addressChanged || subjectSet {
		// Validate that another contact (different object) with the same subject and email does not already exist
		var existing notificationv1alpha1.ContactList
		if err := v.Client.List(ctx, &existing,
			client.MatchingFields{contactSpecKey: buildContactSpecKey(*contactNew)}); err != nil {
			return nil, errors.NewInternalError(fmt.Errorf("failed to list contacts: %w", err))
		}
		for _, c := range existing.Items {
			if c.Name == contactNew.Name && c.Namespace == contactNew.Namespace {
				continue // skip the object being updated
			}
			dup := field.Duplicate(field.NewPath("spec"), contactNew.Spec)
			dup.Detail = fmt.Sprintf("a Contact named %s already has this subject and email in the same Contact namespace", c.Name)
			errs = append(errs, dup)
			break
		}

		// Validate that a User subject exists and has this address
		if contactNew.Spec.SubjectRef != nil && contactNew.Spec.SubjectRef.Kind == "User" {
			fieldErr, err := v.validateUserSubject(ctx, contactNew)
			if err != nil {
				return nil, err
			}
			if fieldErr != nil {
				errs = append(errs, fieldErr)
			}
		}
	}

	return nil, contactValidationResult(errs, contactNew)
}
