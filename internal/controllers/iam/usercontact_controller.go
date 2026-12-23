package iam

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"go.miloapis.com/milo/internal/emailaddress"
	iamv1alpha1 "go.miloapis.com/milo/pkg/apis/iam/v1alpha1"
	notificationv1alpha1 "go.miloapis.com/milo/pkg/apis/notification/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	// contactEmailIndexKey is the field index key used for efficient lookups by normalized email.
	contactEmailIndexKey = "spec.email"

	// contactSubjectNameIndexKey is the field index key used for efficient lookups by SubjectRef.Name.
	contactSubjectNameIndexKey = "spec.subject.name"

	// userContactEmailIndexKey is the field index key for looking up Users by normalized email. It must differ from the keys
	// other controllers in the same manager register on User (userEmailIndexKey, platformInvitationUserEmailIndexKey):
	// a second registration of one key fails the manager's start.
	userContactEmailIndexKey = "iam.miloapis.com/usercontact-useremail"

	// userContactFieldOwner is the field manager name used for server-side apply/patch operations.
	userContactFieldOwner = "user-contact-controller"

	// ContactUserSyncedCondition is the condition type that tracks sync status with a User.
	ContactUserSyncedCondition = notificationv1alpha1.ContactUserSyncedCondition

	// ContactUserSyncedReason indicates the contact was successfully synced with a user.
	ContactUserSyncedReason = "SyncedWithUser"

	// ContactUserUnlinkedReason indicates the contact's user reference was removed.
	ContactUserUnlinkedReason = "UserUnlinked"

	// ContactUserNotLinkedReason indicates the contact names a user that is linked to another contact.
	ContactUserNotLinkedReason = "LinkedToAnotherContact"

	// UserContactSyncedCondition is the condition type that tracks sync status with a Contact.
	UserContactSyncedCondition = "ContactSynced"

	// UserContactSyncedReason indicates the user was successfully synced with a contact.
	UserContactSyncedReason = "SyncedWithContact"

	// UserContactSyncFailedReason indicates the user sync with a contact failed.
	UserContactSyncFailedReason = "SyncFailed"

	// UserContactEmailHeldReason indicates the Contact for the user's email belongs to another subject. A Contact's
	// subject cannot change once set, so the user is linked only when that Contact is released.
	UserContactEmailHeldReason = "EmailHeldByAnotherUser"

	// UserContactAwaitingApprovalReason indicates the user is given no Contact yet because its platform access is not
	// Approved. A Contact puts the user on marketing lists, so it waits for approval.
	UserContactAwaitingApprovalReason = "AwaitingPlatformAccessApproval"

	// UserContactAwaitingVerificationReason indicates the user is approved but its email is not verified yet. Until then
	// the email may be someone else's, so the user gets no Contact with it.
	UserContactAwaitingVerificationReason = "AwaitingEmailVerification"

	// UserContactRemovedReason indicates the user's Contact was deleted because its platform access was Rejected.
	UserContactRemovedReason = "PlatformAccessRejected"
)

// errEmailHeld reports that the Contact for a user's email names another subject. The Contact webhook refuses to
// change a subject, so retrying cannot succeed; the Contact watch reconciles the user when that Contact is released.
var errEmailHeld = errors.New("the Contact for this email belongs to another subject")

// UserContactController reconciles User objects and ensures corresponding Contacts exist.
// A Contact puts the user on marketing lists, so the controller acts on the user's platform access state:
//   - Approved, with a verified email: the user gets a Contact, as described below.
//   - Approved, with an email that is not verified, or not known to be: as for Pending. The email may be someone else's,
//     and so may a Contact with it.
//   - Rejected: the Contacts that name the user are deleted.
//   - Pending, Suspended, or not yet set: no Contact is created, claimed or changed. One that already names the user
//     and has its email is only marked as linked, so it still follows the user if the email changes while it waits.
//
// When such an approved User is created or updated, it searches for existing Contacts with the same email.
// If no Contact is found, a new Contact referencing the User is created.
// If a Contact exists, it updates the Contact to reference the User and syncs the names.
// When the User's email changes, the Contact linked to the User moves to the new email.
//
// status.emailVerification describes the email the auth provider has, which can differ from spec.email once that has
// changed. The User webhook covers a change by a user: it accepts only an email that a linked provider vouches for.
//
// Naming a User does not make a Contact the User's: older Contacts may name a User with someone else's email. Such a
// Contact is left as it is, see chooseContact.
//
// This controller does NOT use finalizers. Instead, it watches Contacts and cleans up
// dangling references (Contacts pointing to deleted Users) when the Contact is reconciled.
type UserContactController struct {
	Client client.Client

	// ContactNamespace is the namespace where new Contacts are created.
	ContactNamespace string
}

// +kubebuilder:rbac:groups=iam.miloapis.com,resources=users,verbs=get;list;watch
// +kubebuilder:rbac:groups=iam.miloapis.com,resources=users/status,verbs=update;patch
// +kubebuilder:rbac:groups=notification.miloapis.com,resources=contacts,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=notification.miloapis.com,resources=contacts/status,verbs=update

// Reconcile is the main reconciliation loop for the UserContactController.
func (r *UserContactController) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := log.FromContext(ctx).WithName("user-contact-controller").WithValues("user", req.Name)
	log.Info("Starting reconciliation")

	user := &iamv1alpha1.User{}
	if err := r.Client.Get(ctx, types.NamespacedName{Name: req.Name}, user); err != nil {
		if apierrors.IsNotFound(err) {
			log.Info("User not found, probably deleted")
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to get User: %w", err)
	}

	// Skip if user is being deleted - we don't use finalizers, so just return
	if !user.DeletionTimestamp.IsZero() {
		log.Info("User is being deleted, skipping reconciliation")
		return ctrl.Result{}, nil
	}

	switch user.Status.PlatformAccess {
	case iamv1alpha1.PlatformAccessStateApproved:
		// No requeue: verifying the email changes the User, which reconciles it again
		if !emailVerified(user) {
			log.Info("User's email is not verified, not creating a Contact", "emailVerification", user.Status.EmailVerification)
			return ctrl.Result{}, r.holdContact(ctx, user, UserContactAwaitingVerificationReason,
				"The user gets a Contact once the auth provider reports the email it holds as verified")
		}
		// Approved users with a verified email get a Contact, below.
	case iamv1alpha1.PlatformAccessStateRejected:
		log.Info("User's platform access is rejected, removing its Contacts")
		if err := r.deleteContactsForUser(ctx, user); err != nil {
			log.Error(err, "Failed to remove contacts for rejected user")
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, r.setUserContactCondition(ctx, user, metav1.ConditionFalse, UserContactRemovedReason,
			"The user's platform access is Rejected, so it has no Contact")
	default:
		log.Info("User's platform access is not approved, not creating a Contact", "platformAccess", user.Status.PlatformAccess)
		return ctrl.Result{}, r.holdContact(ctx, user, UserContactAwaitingApprovalReason,
			"The user gets a Contact once its platform access is Approved")
	}

	// Ensure a Contact exists for this User
	contact, err := r.ensureContactForUser(ctx, user)
	if errors.Is(err, errEmailHeld) {
		log.Info("Contact for this email belongs to another subject, waiting for its release")
		return ctrl.Result{}, r.updateUserStatus(ctx, user, nil, err)
	}
	if err != nil {
		log.Error(err, "Failed to ensure contact for user")
		if statusErr := r.updateUserStatus(ctx, user, nil, err); statusErr != nil {
			log.Error(statusErr, "Failed to update user status on error")
		}
		return ctrl.Result{}, err
	}

	// Update the User status with the Contact status
	if err := r.updateUserStatus(ctx, user, contact, nil); err != nil {
		log.Error(err, "Failed to update user status")
		return ctrl.Result{}, err
	}

	log.Info("Reconciliation completed successfully")
	return ctrl.Result{}, nil
}

// ReconcileContact is called when a Contact is created/updated/deleted.
// It checks if the Contact's SubjectRef points to a valid User.
// If the User no longer exists, it removes the SubjectRef (cleanup of dangling reference).
func (r *UserContactController) ReconcileContact(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := log.FromContext(ctx).WithName("user-contact-controller").WithValues("contact", req.NamespacedName)

	contact := &notificationv1alpha1.Contact{}
	if err := r.Client.Get(ctx, req.NamespacedName, contact); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to get Contact: %w", err)
	}

	// Only process contacts that have a SubjectRef pointing to a User
	if contact.Spec.SubjectRef == nil || contact.Spec.SubjectRef.Kind != "User" {
		return ctrl.Result{}, nil
	}

	// Check if the referenced User exists
	user := &iamv1alpha1.User{}
	err := r.Client.Get(ctx, types.NamespacedName{Name: contact.Spec.SubjectRef.Name}, user)
	if err != nil {
		if apierrors.IsNotFound(err) {
			// User no longer exists, remove the SubjectRef
			log.Info("Referenced user no longer exists, removing SubjectRef", "user", contact.Spec.SubjectRef.Name)
			return r.removeSubjectRefFromContact(ctx, contact)
		}
		return ctrl.Result{}, fmt.Errorf("failed to get User: %w", err)
	}

	// Also treat a user being deleted as "no longer exists"
	if !user.DeletionTimestamp.IsZero() {
		log.Info("Referenced user is being deleted, removing SubjectRef", "user", contact.Spec.SubjectRef.Name)
		return r.removeSubjectRefFromContact(ctx, contact)
	}

	// User exists and is not being deleted - no cleanup needed
	return ctrl.Result{}, nil
}

// deleteContactsForUser deletes every Contact that names the User, so a rejected user leaves the marketing lists.
func (r *UserContactController) deleteContactsForUser(ctx context.Context, user *iamv1alpha1.User) error {
	log := log.FromContext(ctx).WithName("delete-contacts-for-user")

	contactList := &notificationv1alpha1.ContactList{}
	if err := r.Client.List(ctx, contactList,
		client.MatchingFields{contactSubjectNameIndexKey: user.Name}); err != nil {
		return fmt.Errorf("failed to list contacts by subject name: %w", err)
	}

	for i := range contactList.Items {
		contact := &contactList.Items[i]
		if !contactNamesUser(contact, user.Name) {
			continue
		}
		log.Info("Deleting contact of rejected user", "contact", contact.Name, "namespace", contact.Namespace, "user", user.Name)
		if err := r.Client.Delete(ctx, contact); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to delete contact %s: %w", contact.Name, err)
		}
	}

	return nil
}

// setUserContactCondition sets the User's ContactSynced condition, patching the status only when it changes.
func (r *UserContactController) setUserContactCondition(ctx context.Context, user *iamv1alpha1.User, status metav1.ConditionStatus, reason, message string) error {
	patch := client.MergeFrom(user.DeepCopy())
	if !meta.SetStatusCondition(&user.Status.Conditions, metav1.Condition{
		Type:               UserContactSyncedCondition,
		Status:             status,
		Reason:             reason,
		Message:            message,
		LastTransitionTime: metav1.Now(),
	}) {
		return nil
	}
	if err := r.Client.Status().Patch(ctx, user, patch, client.FieldOwner(userContactFieldOwner)); err != nil {
		return fmt.Errorf("failed to patch user status: %w", err)
	}
	return nil
}

// removeSubjectRefFromContact removes the SubjectRef from a Contact.
func (r *UserContactController) removeSubjectRefFromContact(ctx context.Context, contact *notificationv1alpha1.Contact) (ctrl.Result, error) {
	log := log.FromContext(ctx).WithName("remove-subject-ref")

	userName := ""
	if contact.Spec.SubjectRef != nil {
		userName = contact.Spec.SubjectRef.Name
	}

	before := contact.DeepCopy()
	contact.Spec.SubjectRef = nil

	if err := r.Client.Patch(ctx, contact, client.MergeFrom(before), client.FieldOwner(userContactFieldOwner)); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to remove SubjectRef from contact: %w", err)
	}

	// Update the status with UserSynced condition set to False
	meta.SetStatusCondition(&contact.Status.Conditions, metav1.Condition{
		Type:               ContactUserSyncedCondition,
		Status:             metav1.ConditionFalse,
		Reason:             ContactUserUnlinkedReason,
		Message:            fmt.Sprintf("User reference removed (user %s no longer exists)", userName),
		LastTransitionTime: metav1.Now(),
	})

	if err := r.Client.Status().Update(ctx, contact); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to update contact status: %w", err)
	}

	log.Info("Removed dangling SubjectRef from contact", "contact", contact.Name, "user", userName)
	return ctrl.Result{}, nil
}

// updateUserStatus updates the User's status based on the result of the contact sync.
func (r *UserContactController) updateUserStatus(ctx context.Context, user *iamv1alpha1.User, contact *notificationv1alpha1.Contact, syncErr error) error {
	log := log.FromContext(ctx).WithName("update-user-status")

	// Capture original state for patching
	patch := client.MergeFrom(user.DeepCopy())

	var condition metav1.Condition

	if errors.Is(syncErr, errEmailHeld) {
		condition = metav1.Condition{
			Type:               UserContactSyncedCondition,
			Status:             metav1.ConditionFalse,
			Reason:             UserContactEmailHeldReason,
			Message:            "The Contact for this email belongs to another subject; the user is linked when that Contact is released",
			LastTransitionTime: metav1.Now(),
		}
		log.Info("Updating User status: email held by another subject", "user", user.Name)
	} else if syncErr != nil {
		condition = metav1.Condition{
			Type:               UserContactSyncedCondition,
			Status:             metav1.ConditionFalse,
			Reason:             UserContactSyncFailedReason,
			Message:            fmt.Sprintf("Failed to sync contact: %v", syncErr),
			LastTransitionTime: metav1.Now(),
		}
		log.Info("Updating User status with error info", "user", user.Name)
	} else {
		condition = metav1.Condition{
			Type:               UserContactSyncedCondition,
			Status:             metav1.ConditionTrue,
			Reason:             UserContactSyncedReason,
			Message:            fmt.Sprintf("Contact %s is synced", contact.Name),
			LastTransitionTime: metav1.Now(),
		}
		log.Info("Updating User status with contact sync info", "user", user.Name)
	}

	// Calculate changes
	if meta.SetStatusCondition(&user.Status.Conditions, condition) {
		if err := r.Client.Status().Patch(ctx, user, patch, client.FieldOwner(userContactFieldOwner)); err != nil {
			return fmt.Errorf("failed to patch user status: %w", err)
		}
	}

	return nil
}

// ensureContactForUser ensures that a Contact exists for the given User and keeps it in sync.
// It uses the User's own Contact among those that name the User, see chooseContact. Without one, it searches by
// email or creates a new Contact.
// It leaves at most one Contact linked to the User, so a later change of address cannot move another one.
func (r *UserContactController) ensureContactForUser(ctx context.Context, user *iamv1alpha1.User) (*notificationv1alpha1.Contact, error) {
	log := log.FromContext(ctx).WithName("ensure-contact-for-user").WithValues("user", user.Name, "email", user.Spec.Email)

	contacts, err := r.contactsWithSubjectName(ctx, user)
	if err != nil {
		return nil, err
	}
	contact := r.chooseContact(contacts, user)
	if contact == nil {
		return r.claimContactByEmail(ctx, user)
	}
	log.Info("Found existing contact of this user", "contact", contact.Name)

	if err := r.unlinkOtherContacts(ctx, contacts, contact, user); err != nil {
		return nil, err
	}

	if !emailaddress.Same(contact.Spec.Email, user.Spec.Email) {
		// Before moving the contact, delete any unlinked contacts with the user's new email
		// to prevent duplicate emails across contacts
		if err := r.deleteUnlinkedContactsWithEmail(ctx, user.Spec.Email, contact); err != nil {
			return nil, err
		}
	}

	if err := r.syncContactWithUser(ctx, contact, user); err != nil {
		return nil, err
	}
	return contact, nil
}

// holdContact reports why the User gets no Contact yet and marks the one it already has, if any.
func (r *UserContactController) holdContact(ctx context.Context, user *iamv1alpha1.User, reason, message string) error {
	if err := r.setUserContactCondition(ctx, user, metav1.ConditionFalse, reason, message); err != nil {
		return err
	}
	return r.markExistingContact(ctx, user)
}

// markExistingContact marks the Contact that names the User and has its email as the linked one. It writes only the
// status of Contacts: it serves Users that wait for approval or for verification of their email, which get no Contact
// and whose Contacts stay as they are.
func (r *UserContactController) markExistingContact(ctx context.Context, user *iamv1alpha1.User) error {
	contacts, err := r.contactsWithSubjectName(ctx, user)
	if err != nil {
		return err
	}
	contact := r.chooseContact(contacts, user)
	if contact == nil || !emailaddress.Same(contact.Spec.Email, user.Spec.Email) {
		return nil
	}
	if err := r.unlinkOtherContacts(ctx, contacts, contact, user); err != nil {
		return err
	}
	return r.setContactUserSynced(ctx, contact, metav1.ConditionTrue, ContactUserSyncedReason,
		fmt.Sprintf("Contact linked to user %s", user.Name))
}

// contactsWithSubjectName lists the Contacts whose subject has the User's name.
func (r *UserContactController) contactsWithSubjectName(ctx context.Context, user *iamv1alpha1.User) ([]notificationv1alpha1.Contact, error) {
	contactList := &notificationv1alpha1.ContactList{}
	if err := r.Client.List(ctx, contactList,
		client.MatchingFields{contactSubjectNameIndexKey: user.Name}); err != nil {
		return nil, fmt.Errorf("failed to list contacts by subject name: %w", err)
	}
	return contactList.Items, nil
}

// unlinkOtherContacts marks every linked Contact of the User except own, an element of contacts, as not linked.
func (r *UserContactController) unlinkOtherContacts(ctx context.Context, contacts []notificationv1alpha1.Contact, own *notificationv1alpha1.Contact, user *iamv1alpha1.User) error {
	for i := range contacts {
		other := &contacts[i]
		if other == own || !contactNamesUser(other, user.Name) || !r.contactLinked(other, user) {
			continue
		}
		if err := r.setContactUserSynced(ctx, other, metav1.ConditionFalse, ContactUserNotLinkedReason,
			"The User this Contact names is linked to another Contact"); err != nil {
			return err
		}
	}
	return nil
}

// chooseContact returns the User's own Contact among contacts, or nil when none is. In order of preference:
//  1. a Contact that names the User and has its email, a linked one first
//  2. a linked Contact that names the User, whose email is the one the User had before
//
// Any other Contact that names the User has an email that was never the User's, as far as Milo knows.
func (r *UserContactController) chooseContact(contacts []notificationv1alpha1.Contact, user *iamv1alpha1.User) *notificationv1alpha1.Contact {
	var own []*notificationv1alpha1.Contact
	for i := range contacts {
		contact := &contacts[i]
		if contactNamesUser(contact, user.Name) &&
			(emailaddress.Same(contact.Spec.Email, user.Spec.Email) || r.contactLinked(contact, user)) {
			own = append(own, contact)
		}
	}
	if len(own) == 0 {
		return nil
	}
	return slices.MinFunc(own, func(a, b *notificationv1alpha1.Contact) int {
		return cmp.Or(
			trueFirst(emailaddress.Same(a.Spec.Email, user.Spec.Email), emailaddress.Same(b.Spec.Email, user.Spec.Email)),
			trueFirst(r.contactLinked(a, user), r.contactLinked(b, user)),
			trueFirst(r.isDefaultContact(a, user), r.isDefaultContact(b, user)),
			compareContactAge(a, b),
		)
	})
}

// contactLinked reports whether Milo linked the Contact to the User it names. A Contact without the condition counts
// when it is the one Milo creates for the User: the status write that follows the creation may have failed.
func (r *UserContactController) contactLinked(contact *notificationv1alpha1.Contact, user *iamv1alpha1.User) bool {
	if c := meta.FindStatusCondition(contact.Status.Conditions, ContactUserSyncedCondition); c != nil {
		return c.Status == metav1.ConditionTrue
	}
	return r.isDefaultContact(contact, user)
}

// isDefaultContact reports whether the Contact has the namespace and name Milo gives the Contact it creates for the User.
func (r *UserContactController) isDefaultContact(contact *notificationv1alpha1.Contact, user *iamv1alpha1.User) bool {
	return contact.Namespace == r.ContactNamespace && contact.Name == defaultContactName(user)
}

func defaultContactName(user *iamv1alpha1.User) string {
	return "user-" + user.Name
}

// compareContactAge orders Contacts by age, the oldest first, then by namespace and name.
func compareContactAge(a, b *notificationv1alpha1.Contact) int {
	return cmp.Or(
		a.CreationTimestamp.Compare(b.CreationTimestamp.Time),
		strings.Compare(a.Namespace, b.Namespace),
		strings.Compare(a.Name, b.Name),
	)
}

func trueFirst(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return -1
	default:
		return 1
	}
}

// claimContactByEmail links the user to the Contact with its email, or creates one when there is none.
// A Contact that names another subject is not taken: its subject cannot change.
// Among several Contacts with the email, the oldest is taken.
func (r *UserContactController) claimContactByEmail(ctx context.Context, user *iamv1alpha1.User) (*notificationv1alpha1.Contact, error) {
	log := log.FromContext(ctx).WithName("claim-contact-by-email").WithValues("user", user.Name, "email", user.Spec.Email)

	// Search for existing Contacts with the same email across all namespaces.
	contactList := &notificationv1alpha1.ContactList{}
	if err := r.Client.List(ctx, contactList,
		client.MatchingFields{contactEmailIndexKey: emailaddress.Normalize(user.Spec.Email)}); err != nil {
		return nil, fmt.Errorf("failed to list contacts by email: %w", err)
	}

	if len(contactList.Items) > 0 {
		// Several match when their emails differ only in case, from before emails were compared without it
		for i := range contactList.Items {
			// Any subject here is another one: ensureContactForUser looks for a Contact naming this User first
			if contact := &contactList.Items[i]; contact.Spec.SubjectRef != nil {
				log.Info("Found existing contact with same email, held by another subject", "contact", contact.Name)
				return nil, errEmailHeld
			}
		}
		oldest := slices.MinFunc(contactList.Items, func(a, b notificationv1alpha1.Contact) int {
			return compareContactAge(&a, &b)
		})
		contact := &oldest
		log.Info("Found existing contact with same email", "contact", contact.Name)
		if err := r.syncContactWithUser(ctx, contact, user); err != nil {
			return nil, err
		}
		return contact, nil
	}

	// No Contact found, create a new one
	log.Info("No contact found, creating new contact")
	return r.createContactForUser(ctx, user)
}

// deleteUnlinkedContactsWithEmail deletes any contacts with the given email that don't have a SubjectRef.
// This is used to clean up newsletter contacts when a user changes their email to match.
// The own parameter is the user's own contact, which is skipped.
func (r *UserContactController) deleteUnlinkedContactsWithEmail(ctx context.Context, email string, own *notificationv1alpha1.Contact) error {
	log := log.FromContext(ctx).WithName("delete-unlinked-contacts")

	contactList := &notificationv1alpha1.ContactList{}
	if err := r.Client.List(ctx, contactList,
		client.MatchingFields{contactEmailIndexKey: emailaddress.Normalize(email)}); err != nil {
		return fmt.Errorf("failed to list contacts by email: %w", err)
	}

	for i := range contactList.Items {
		contact := &contactList.Items[i]

		// Skip the user's own contact
		if contact.Namespace == own.Namespace && contact.Name == own.Name {
			continue
		}

		// Only delete contacts without a SubjectRef (unlinked newsletter contacts)
		if contact.Spec.SubjectRef == nil {
			log.Info("Deleting unlinked contact with same email", "contact", contact.Name, "namespace", contact.Namespace, "email", email)
			if err := r.Client.Delete(ctx, contact); err != nil {
				if !apierrors.IsNotFound(err) {
					return fmt.Errorf("failed to delete unlinked contact %s: %w", contact.Name, err)
				}
			}
		}
	}

	return nil
}

// syncContactWithUser synchronizes the Contact with the User's data.
// It updates the SubjectRef to point to the User, syncs email and names, and marks the Contact as linked.
func (r *UserContactController) syncContactWithUser(ctx context.Context, contact *notificationv1alpha1.Contact, user *iamv1alpha1.User) error {
	log := log.FromContext(ctx).WithName("sync-contact-with-user")

	if contactMatchesUser(contact, user) {
		log.Info("Contact already in sync with user, no update needed", "contact", contact.Name)
	} else {
		before := contact.DeepCopy()

		// Only update SubjectRef if it doesn't already point to this user.
		// This avoids triggering the webhook's immutability check for minor corrections (like missing APIGroup).
		if !contactNamesUser(contact, user.Name) {
			contact.Spec.SubjectRef = userSubject(user)
		}

		contact.Spec.Email = user.Spec.Email
		contact.Spec.GivenName = user.Spec.GivenName
		contact.Spec.FamilyName = user.Spec.FamilyName

		if err := r.Client.Patch(ctx, contact, client.MergeFrom(before), client.FieldOwner(userContactFieldOwner)); err != nil {
			return fmt.Errorf("failed to sync contact with user: %w", err)
		}
		log.Info("Synced contact with user", "contact", contact.Name, "user", user.Name, "email", user.Spec.Email)
	}

	// Also for a Contact that already matched: only a linked Contact follows the User's next change of address
	return r.setContactUserSynced(ctx, contact, metav1.ConditionTrue, ContactUserSyncedReason,
		fmt.Sprintf("Contact synced with user %s", user.Name))
}

// setContactUserSynced sets the Contact's UserSynced condition when it does not have the given status yet.
// The update carries the resourceVersion read, so it conflicts instead of undoing the conditions an email provider's
// controller writes to the same list.
func (r *UserContactController) setContactUserSynced(ctx context.Context, contact *notificationv1alpha1.Contact, status metav1.ConditionStatus, reason, message string) error {
	if meta.IsStatusConditionPresentAndEqual(contact.Status.Conditions, ContactUserSyncedCondition, status) {
		return nil
	}
	meta.SetStatusCondition(&contact.Status.Conditions, metav1.Condition{
		Type:               ContactUserSyncedCondition,
		Status:             status,
		Reason:             reason,
		Message:            message,
		LastTransitionTime: metav1.Now(),
	})
	if err := r.Client.Status().Update(ctx, contact); err != nil {
		return fmt.Errorf("failed to update contact status: %w", err)
	}
	return nil
}

func userSubject(user *iamv1alpha1.User) *notificationv1alpha1.SubjectReference {
	return &notificationv1alpha1.SubjectReference{
		APIGroup: iamv1alpha1.SchemeGroupVersion.Group,
		Kind:     "User",
		Name:     user.Name,
		// Namespace is omitted for cluster-scoped resources like User
	}
}

// createContactForUser creates a new Contact for the given User.
func (r *UserContactController) createContactForUser(ctx context.Context, user *iamv1alpha1.User) (*notificationv1alpha1.Contact, error) {
	log := log.FromContext(ctx).WithName("create-contact-for-user")

	// The second name is for a User whose first is taken by a Contact with someone else's email
	for _, name := range []string{defaultContactName(user), defaultContactName(user) + "-2"} {
		contact := &notificationv1alpha1.Contact{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: r.ContactNamespace,
			},
			Spec: notificationv1alpha1.ContactSpec{
				Email:      user.Spec.Email,
				GivenName:  user.Spec.GivenName,
				FamilyName: user.Spec.FamilyName,
				SubjectRef: userSubject(user),
			},
		}

		err := r.Client.Create(ctx, contact)
		if err == nil {
			log.Info("Created contact for user", "contact", name, "user", user.Name)
		} else if apierrors.IsAlreadyExists(err) {
			// Created since the lists were read, or not the User's
			contact = &notificationv1alpha1.Contact{}
			if getErr := r.Client.Get(ctx, types.NamespacedName{Name: name, Namespace: r.ContactNamespace}, contact); getErr != nil {
				return nil, fmt.Errorf("failed to get existing contact: %w", getErr)
			}
			sameEmail := emailaddress.Same(contact.Spec.Email, user.Spec.Email)
			unclaimed := contact.Spec.SubjectRef == nil && sameEmail
			own := contactNamesUser(contact, user.Name) && (sameEmail || r.contactLinked(contact, user))
			if !unclaimed && !own {
				log.Info("Contact name is taken by a contact that is not the user's", "contact", name)
				continue
			}
			log.Info("Contact already exists, attempting to update", "contact", name)
		} else {
			return nil, fmt.Errorf("failed to create contact: %w", err)
		}

		if err := r.syncContactWithUser(ctx, contact, user); err != nil {
			return nil, err
		}
		return contact, nil
	}

	return nil, fmt.Errorf("every name for the contact of user %s is taken by a contact that is not the user's", user.Name)
}

// findContactsForDeletedUser finds all Contacts that reference a given User.
// Used to trigger Contact reconciliation when a User is deleted.
func (r *UserContactController) findContactsForDeletedUser(ctx context.Context, obj client.Object) []reconcile.Request {
	user, ok := obj.(*iamv1alpha1.User)
	if !ok {
		return nil
	}

	// Only trigger for deleted users
	if user.DeletionTimestamp.IsZero() {
		return nil
	}

	log := log.FromContext(ctx).WithName("find-contacts-for-deleted-user")

	// Find all contacts that reference this user
	contactList := &notificationv1alpha1.ContactList{}
	if err := r.Client.List(ctx, contactList,
		client.MatchingFields{contactSubjectNameIndexKey: user.Name}); err != nil {
		log.Error(err, "Failed to list contacts for deleted user")
		return nil
	}

	var requests []reconcile.Request
	for _, contact := range contactList.Items {
		if contactNamesUser(&contact, user.Name) {
			requests = append(requests, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      contact.Name,
					Namespace: contact.Namespace,
				},
			})
		}
	}

	if len(requests) > 0 {
		log.Info("Found contacts to clean up for deleted user", "user", user.Name, "count", len(requests))
	}

	return requests
}

// findUsersWaitingForContact finds the Users with a Contact's email that are not linked to it.
// Used to reconcile a user whose email is held when that Contact is released or deleted, and to link a new Contact
// that names its own User. Reconciling a User writes nothing once its Contacts have their conditions, so a Contact
// that names the User and stays unlinked does not make this loop.
func (r *UserContactController) findUsersWaitingForContact(ctx context.Context, obj client.Object) []reconcile.Request {
	contact, ok := obj.(*notificationv1alpha1.Contact)
	if !ok || emailaddress.Normalize(contact.Spec.Email) == "" {
		return nil
	}

	log := log.FromContext(ctx).WithName("find-users-waiting-for-contact")

	userList := &iamv1alpha1.UserList{}
	if err := r.Client.List(ctx, userList,
		client.MatchingFields{userContactEmailIndexKey: emailaddress.Normalize(contact.Spec.Email)}); err != nil {
		log.Error(err, "Failed to list users by email")
		return nil
	}

	var requests []reconcile.Request
	for _, user := range userList.Items {
		// Already linked: the User's own events cover the rest
		if contactNamesUser(contact, user.Name) &&
			meta.IsStatusConditionTrue(contact.Status.Conditions, ContactUserSyncedCondition) {
			continue
		}
		requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{Name: user.Name}})
	}

	return requests
}

// SetupWithManager sets up the controller with the Manager.
func (r *UserContactController) SetupWithManager(mgr ctrl.Manager) error {
	log := log.Log.WithName("user-contact-controller")
	log.Info("Setting up UserContactController with Manager")

	// Create an index on Contact.spec.email for efficient lookups when creating contacts
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &notificationv1alpha1.Contact{}, contactEmailIndexKey, indexContactByEmail); err != nil {
		return fmt.Errorf("failed to set field index on Contact by spec.email: %w", err)
	}

	// Create an index on Contact.spec.subject.name for efficient lookups
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &notificationv1alpha1.Contact{}, contactSubjectNameIndexKey, indexContactBySubjectName); err != nil {
		return fmt.Errorf("failed to set field index on Contact by spec.subject.name: %w", err)
	}

	// Create an index on User.spec.email, so a released Contact finds the users waiting for its email
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &iamv1alpha1.User{}, userContactEmailIndexKey, indexUserByEmail); err != nil {
		return fmt.Errorf("failed to set field index on User by spec.email: %w", err)
	}

	// Build the controller that watches Users, and the Contacts that may free a user's email
	if err := ctrl.NewControllerManagedBy(mgr).
		For(&iamv1alpha1.User{}).
		Watches(&notificationv1alpha1.Contact{}, handler.EnqueueRequestsFromMapFunc(r.findUsersWaitingForContact)).
		Named("user-contact").
		Complete(r); err != nil {
		return fmt.Errorf("failed to build user-contact controller: %w", err)
	}

	// Build a separate controller that watches Contacts for cleanup
	// This handles removing dangling SubjectRefs when Users are deleted
	if err := ctrl.NewControllerManagedBy(mgr).
		For(&notificationv1alpha1.Contact{}).
		Watches(&iamv1alpha1.User{}, handler.EnqueueRequestsFromMapFunc(r.findContactsForDeletedUser)).
		Named("user-contact-cleanup").
		Complete(reconcile.Func(r.ReconcileContact)); err != nil {
		return fmt.Errorf("failed to build user-contact-cleanup controller: %w", err)
	}

	return nil
}

// indexContactByEmail indexes a Contact by its normalized email.
func indexContactByEmail(obj client.Object) []string {
	contact, ok := obj.(*notificationv1alpha1.Contact)
	if !ok {
		return nil
	}
	email := emailaddress.Normalize(contact.Spec.Email)
	if email == "" {
		return nil
	}
	return []string{email}
}

// indexContactBySubjectName indexes a Contact by the name of its subject.
func indexContactBySubjectName(obj client.Object) []string {
	contact, ok := obj.(*notificationv1alpha1.Contact)
	if !ok {
		return nil
	}
	if contact.Spec.SubjectRef == nil || contact.Spec.SubjectRef.Name == "" {
		return nil
	}
	return []string{contact.Spec.SubjectRef.Name}
}

// indexUserByEmail indexes a User by its normalized email.
func indexUserByEmail(obj client.Object) []string {
	user, ok := obj.(*iamv1alpha1.User)
	if !ok {
		return nil
	}
	email := emailaddress.Normalize(user.Spec.Email)
	if email == "" {
		return nil
	}
	return []string{email}
}

// contactNamesUser reports whether the Contact's subject is the named User.
func contactNamesUser(contact *notificationv1alpha1.Contact, userName string) bool {
	return contact.Spec.SubjectRef != nil &&
		contact.Spec.SubjectRef.Kind == "User" &&
		contact.Spec.SubjectRef.Name == userName
}

// contactMatchesUser reports whether the Contact already names the User and carries its email and names.
func contactMatchesUser(contact *notificationv1alpha1.Contact, user *iamv1alpha1.User) bool {
	return contactNamesUser(contact, user.Name) &&
		contact.Spec.Email == user.Spec.Email &&
		contact.Spec.GivenName == user.Spec.GivenName &&
		contact.Spec.FamilyName == user.Spec.FamilyName
}
