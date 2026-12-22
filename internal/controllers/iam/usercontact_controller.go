package iam

import (
	"context"
	"errors"
	"fmt"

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
	// contactEmailIndexKey is the field index key used for efficient lookups by email.
	contactEmailIndexKey = "spec.email"

	// contactSubjectNameIndexKey is the field index key used for efficient lookups by SubjectRef.Name.
	contactSubjectNameIndexKey = "spec.subject.name"

	// userContactEmailIndexKey is the field index key for looking up Users by email. It must differ from the keys
	// other controllers in the same manager register on User (userEmailIndexKey, platformInvitationUserEmailIndexKey):
	// a second registration of one key fails the manager's start.
	userContactEmailIndexKey = "iam.miloapis.com/usercontact-useremail"

	// userContactFieldOwner is the field manager name used for server-side apply/patch operations.
	userContactFieldOwner = "user-contact-controller"

	// ContactUserSyncedCondition is the condition type that tracks sync status with a User.
	ContactUserSyncedCondition = "UserSynced"

	// ContactUserSyncedReason indicates the contact was successfully synced with a user.
	ContactUserSyncedReason = "SyncedWithUser"

	// ContactUserUnlinkedReason indicates the contact's user reference was removed.
	ContactUserUnlinkedReason = "UserUnlinked"

	// UserContactSyncedCondition is the condition type that tracks sync status with a Contact.
	UserContactSyncedCondition = "ContactSynced"

	// UserContactSyncedReason indicates the user was successfully synced with a contact.
	UserContactSyncedReason = "SyncedWithContact"

	// UserContactSyncFailedReason indicates the user sync with a contact failed.
	UserContactSyncFailedReason = "SyncFailed"

	// UserContactEmailHeldReason indicates the Contact for the user's email belongs to another subject. A Contact's
	// subject cannot change once set, so the user is linked only when that Contact is released.
	UserContactEmailHeldReason = "EmailHeldByAnotherUser"

	// UserContactAwaitingApprovalReason indicates the user has no Contact yet because its platform access is not
	// Approved. A Contact puts the user on marketing lists, so it waits for approval.
	UserContactAwaitingApprovalReason = "AwaitingPlatformAccessApproval"

	// UserContactRemovedReason indicates the user's Contact was deleted because its platform access was Rejected.
	UserContactRemovedReason = "PlatformAccessRejected"
)

// errEmailHeld reports that the Contact for a user's email names another subject. The Contact webhook refuses to
// change a subject, so retrying cannot succeed; the Contact watch reconciles the user when that Contact is released.
var errEmailHeld = errors.New("the Contact for this email belongs to another subject")

// UserContactController reconciles User objects and ensures corresponding Contacts exist.
// A Contact puts the user on marketing lists, so the controller acts on the user's platform access state:
//   - Approved: the user gets a Contact, as described below.
//   - Rejected: the Contacts that name the user are deleted.
//   - Pending, Suspended, or not yet set: no Contact is created or linked, and an existing one is kept.
//
// When an approved User is created or updated, it searches for existing Contacts with the same email.
// If no Contact is found, a new Contact referencing the User is created.
// If a Contact exists, it updates the Contact to reference the User and syncs the email.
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
		// Approved users get a Contact, below.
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
		return ctrl.Result{}, r.setUserContactCondition(ctx, user, metav1.ConditionFalse, UserContactAwaitingApprovalReason,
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
// It first searches for Contacts that already reference this User (by SubjectRef.Name).
// If found, it syncs the email address if it has changed.
// If not found, it searches by email or creates a new Contact.
// It also cleans up any unlinked contacts with the same email to prevent duplicates.
func (r *UserContactController) ensureContactForUser(ctx context.Context, user *iamv1alpha1.User) (*notificationv1alpha1.Contact, error) {
	log := log.FromContext(ctx).WithName("ensure-contact-for-user").WithValues("user", user.Name, "email", user.Spec.Email)

	// First, search for Contacts that already reference this user (by SubjectRef.Name).
	// This handles the case where the user's email has changed.
	existingContactList := &notificationv1alpha1.ContactList{}
	if err := r.Client.List(ctx, existingContactList,
		client.MatchingFields{contactSubjectNameIndexKey: user.Name}); err != nil {
		return nil, fmt.Errorf("failed to list contacts by subject name: %w", err)
	}

	// Filter to only contacts that reference this User (Kind=User check)
	for i := range existingContactList.Items {
		contact := &existingContactList.Items[i]
		if contactNamesUser(contact, user.Name) {
			log.Info("Found existing contact referencing this user", "contact", contact.Name)

			// Before syncing, delete any unlinked contacts with the user's new email
			// to prevent duplicate emails across contacts
			if err := r.deleteUnlinkedContactsWithEmail(ctx, user.Spec.Email, contact.Name); err != nil {
				return nil, err
			}

			if err := r.syncContactWithUser(ctx, contact, user); err != nil {
				return nil, err
			}
			return contact, nil
		}
	}

	// No contact referencing this user found.
	return r.claimContactByEmail(ctx, user)
}

// claimContactByEmail links the user to the Contact with its email, or creates one when there is none.
// A Contact that names another subject is not taken: its subject cannot change.
func (r *UserContactController) claimContactByEmail(ctx context.Context, user *iamv1alpha1.User) (*notificationv1alpha1.Contact, error) {
	log := log.FromContext(ctx).WithName("claim-contact-by-email").WithValues("user", user.Name, "email", user.Spec.Email)

	// Search for existing Contacts with the same email across all namespaces.
	contactList := &notificationv1alpha1.ContactList{}
	if err := r.Client.List(ctx, contactList,
		client.MatchingFields{contactEmailIndexKey: user.Spec.Email}); err != nil {
		return nil, fmt.Errorf("failed to list contacts by email: %w", err)
	}

	if len(contactList.Items) > 0 {
		// Contact with same email exists, update it with SubjectRef
		contact := &contactList.Items[0]
		// Any subject here is another one: ensureContactForUser looks for a Contact naming this User first
		if contact.Spec.SubjectRef != nil {
			log.Info("Found existing contact with same email, held by another subject", "contact", contact.Name)
			return nil, errEmailHeld
		}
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
// The excludeContactName parameter is used to skip the user's own contact.
func (r *UserContactController) deleteUnlinkedContactsWithEmail(ctx context.Context, email string, excludeContactName string) error {
	log := log.FromContext(ctx).WithName("delete-unlinked-contacts")

	contactList := &notificationv1alpha1.ContactList{}
	if err := r.Client.List(ctx, contactList,
		client.MatchingFields{contactEmailIndexKey: email}); err != nil {
		return fmt.Errorf("failed to list contacts by email: %w", err)
	}

	for i := range contactList.Items {
		contact := &contactList.Items[i]

		// Skip the user's own contact
		if contact.Name == excludeContactName {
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
// It updates the SubjectRef to point to the User and syncs email.
func (r *UserContactController) syncContactWithUser(ctx context.Context, contact *notificationv1alpha1.Contact, user *iamv1alpha1.User) error {
	log := log.FromContext(ctx).WithName("sync-contact-with-user")

	if contactMatchesUser(contact, user) {
		log.Info("Contact already in sync with user, no update needed", "contact", contact.Name)
		return nil
	}

	// Update the Contact
	before := contact.DeepCopy()

	// Only update SubjectRef if it doesn't already point to this user.
	// This avoids triggering the webhook's immutability check for minor corrections (like missing APIGroup).
	if !contactNamesUser(contact, user.Name) {
		contact.Spec.SubjectRef = &notificationv1alpha1.SubjectReference{
			APIGroup: iamv1alpha1.SchemeGroupVersion.Group,
			Kind:     "User",
			Name:     user.Name,
			// Namespace is omitted for cluster-scoped resources like User
		}
	}

	contact.Spec.Email = user.Spec.Email
	contact.Spec.GivenName = user.Spec.GivenName
	contact.Spec.FamilyName = user.Spec.FamilyName

	if err := r.Client.Patch(ctx, contact, client.MergeFrom(before), client.FieldOwner(userContactFieldOwner)); err != nil {
		return fmt.Errorf("failed to sync contact with user: %w", err)
	}

	// Update the status with UserSynced condition
	meta.SetStatusCondition(&contact.Status.Conditions, metav1.Condition{
		Type:               ContactUserSyncedCondition,
		Status:             metav1.ConditionTrue,
		Reason:             ContactUserSyncedReason,
		Message:            fmt.Sprintf("Contact synced with user %s", user.Name),
		LastTransitionTime: metav1.Now(),
	})

	if err := r.Client.Status().Update(ctx, contact); err != nil {
		return fmt.Errorf("failed to update contact status: %w", err)
	}

	log.Info("Synced contact with user", "contact", contact.Name, "user", user.Name, "email", user.Spec.Email)
	return nil
}

// createContactForUser creates a new Contact for the given User.
func (r *UserContactController) createContactForUser(ctx context.Context, user *iamv1alpha1.User) (*notificationv1alpha1.Contact, error) {
	log := log.FromContext(ctx).WithName("create-contact-for-user")

	contactName := fmt.Sprintf("user-%s", user.Name)

	contact := &notificationv1alpha1.Contact{
		ObjectMeta: metav1.ObjectMeta{
			Name:      contactName,
			Namespace: r.ContactNamespace,
		},
		Spec: notificationv1alpha1.ContactSpec{
			Email:      user.Spec.Email,
			GivenName:  user.Spec.GivenName,
			FamilyName: user.Spec.FamilyName,
			SubjectRef: &notificationv1alpha1.SubjectReference{
				APIGroup: iamv1alpha1.SchemeGroupVersion.Group,
				Kind:     "User",
				Name:     user.Name,
				// Namespace is omitted for cluster-scoped resources like User
			},
		},
	}

	if err := r.Client.Create(ctx, contact); err != nil {
		if apierrors.IsAlreadyExists(err) {
			// Contact already exists (race condition), try to update it instead
			log.Info("Contact already exists, attempting to update", "contact", contactName)
			existingContact := &notificationv1alpha1.Contact{}
			if getErr := r.Client.Get(ctx, types.NamespacedName{Name: contactName, Namespace: r.ContactNamespace}, existingContact); getErr != nil {
				return nil, fmt.Errorf("failed to get existing contact: %w", getErr)
			}
			if err := r.syncContactWithUser(ctx, existingContact, user); err != nil {
				return nil, err
			}
			return existingContact, nil
		}
		return nil, fmt.Errorf("failed to create contact: %w", err)
	}

	// Update the status with UserSynced condition
	meta.SetStatusCondition(&contact.Status.Conditions, metav1.Condition{
		Type:               ContactUserSyncedCondition,
		Status:             metav1.ConditionTrue,
		Reason:             ContactUserSyncedReason,
		Message:            fmt.Sprintf("Contact created and synced with user %s", user.Name),
		LastTransitionTime: metav1.Now(),
	})

	if err := r.Client.Status().Update(ctx, contact); err != nil {
		return nil, fmt.Errorf("failed to update contact status: %w", err)
	}

	log.Info("Created contact for user", "contact", contactName, "user", user.Name)
	return contact, nil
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

// findUsersWaitingForContact finds the Users with a Contact's email that the Contact does not name.
// Used to reconcile a user whose email is held when that Contact is released or deleted.
func (r *UserContactController) findUsersWaitingForContact(ctx context.Context, obj client.Object) []reconcile.Request {
	contact, ok := obj.(*notificationv1alpha1.Contact)
	if !ok || contact.Spec.Email == "" {
		return nil
	}

	log := log.FromContext(ctx).WithName("find-users-waiting-for-contact")

	userList := &iamv1alpha1.UserList{}
	if err := r.Client.List(ctx, userList,
		client.MatchingFields{userContactEmailIndexKey: contact.Spec.Email}); err != nil {
		log.Error(err, "Failed to list users by email")
		return nil
	}

	var requests []reconcile.Request
	for _, user := range userList.Items {
		// The Contact's own subject is reconciled through its own events
		if contactNamesUser(contact, user.Name) {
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

// indexContactByEmail indexes a Contact by its email.
func indexContactByEmail(obj client.Object) []string {
	contact, ok := obj.(*notificationv1alpha1.Contact)
	if !ok {
		return nil
	}
	if contact.Spec.Email == "" {
		return nil
	}
	return []string{contact.Spec.Email}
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

// indexUserByEmail indexes a User by its email.
func indexUserByEmail(obj client.Object) []string {
	user, ok := obj.(*iamv1alpha1.User)
	if !ok {
		return nil
	}
	if user.Spec.Email == "" {
		return nil
	}
	return []string{user.Spec.Email}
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
