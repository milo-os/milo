package iam

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	iamv1alpha1 "go.miloapis.com/milo/pkg/apis/iam/v1alpha1"
	notificationv1alpha1 "go.miloapis.com/milo/pkg/apis/notification/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const testContactNamespace = "milo-system"

func setupUserContactTestScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	_ = iamv1alpha1.AddToScheme(scheme)
	_ = notificationv1alpha1.AddToScheme(scheme)
	return scheme
}

func TestUserContactController_CreateContactForNewUser(t *testing.T) {
	scheme := setupUserContactTestScheme()

	user := &iamv1alpha1.User{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-user",
			UID:  "test-user-uid",
		},
		Spec: iamv1alpha1.UserSpec{
			Email:      "test@example.com",
			GivenName:  "Test",
			FamilyName: "User",
		},
		Status: approvedAndVerified(),
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(user).
		WithStatusSubresource(&notificationv1alpha1.Contact{}).
		WithStatusSubresource(&iamv1alpha1.User{}).
		WithIndex(&notificationv1alpha1.Contact{}, contactEmailIndexKey, indexContactByEmail).
		WithIndex(&notificationv1alpha1.Contact{}, contactSubjectNameIndexKey, indexContactBySubjectName).
		Build()

	controller := &UserContactController{
		Client:           fakeClient,
		ContactNamespace: testContactNamespace,
	}

	ctx := context.Background()

	// Reconciliation should create the contact
	result, err := controller.Reconcile(ctx, reconcile.Request{
		NamespacedName: types.NamespacedName{Name: user.Name},
	})
	require.NoError(t, err)
	assert.False(t, result.Requeue)

	// Verify the contact was created
	contact := &notificationv1alpha1.Contact{}
	err = fakeClient.Get(ctx, types.NamespacedName{Name: "user-test-user", Namespace: testContactNamespace}, contact)
	require.NoError(t, err)

	assert.Equal(t, user.Spec.Email, contact.Spec.Email)
	assert.Equal(t, user.Spec.GivenName, contact.Spec.GivenName)
	assert.Equal(t, user.Spec.FamilyName, contact.Spec.FamilyName)
	assert.NotNil(t, contact.Spec.SubjectRef)
	assert.Equal(t, "User", contact.Spec.SubjectRef.Kind)
	assert.Equal(t, user.Name, contact.Spec.SubjectRef.Name)
	assert.Equal(t, iamv1alpha1.SchemeGroupVersion.Group, contact.Spec.SubjectRef.APIGroup)
}

func TestUserContactController_UpdateExistingContactWithUserReference(t *testing.T) {
	scheme := setupUserContactTestScheme()

	user := &iamv1alpha1.User{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-user",
			UID:  "test-user-uid",
		},
		Spec: iamv1alpha1.UserSpec{
			Email:      "test@example.com",
			GivenName:  "Test",
			FamilyName: "User",
		},
		Status: approvedAndVerified(),
	}

	// Pre-existing contact without SubjectRef
	existingContact := &notificationv1alpha1.Contact{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "existing-contact",
			Namespace: testContactNamespace,
		},
		Spec: notificationv1alpha1.ContactSpec{
			Email:      "test@example.com",
			GivenName:  "Existing",
			FamilyName: "Contact",
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(user, existingContact).
		WithStatusSubresource(&notificationv1alpha1.Contact{}).
		WithStatusSubresource(&iamv1alpha1.User{}).
		WithIndex(&notificationv1alpha1.Contact{}, contactEmailIndexKey, indexContactByEmail).
		WithIndex(&notificationv1alpha1.Contact{}, contactSubjectNameIndexKey, indexContactBySubjectName).
		Build()

	controller := &UserContactController{
		Client:           fakeClient,
		ContactNamespace: testContactNamespace,
	}

	ctx := context.Background()

	result, err := controller.Reconcile(ctx, reconcile.Request{
		NamespacedName: types.NamespacedName{Name: user.Name},
	})
	require.NoError(t, err)
	assert.False(t, result.Requeue)

	// Verify the existing contact was updated with SubjectRef
	updatedContact := &notificationv1alpha1.Contact{}
	err = fakeClient.Get(ctx, types.NamespacedName{Name: "existing-contact", Namespace: testContactNamespace}, updatedContact)
	require.NoError(t, err)

	assert.NotNil(t, updatedContact.Spec.SubjectRef)
	assert.Equal(t, "User", updatedContact.Spec.SubjectRef.Kind)
	assert.Equal(t, user.Name, updatedContact.Spec.SubjectRef.Name)
	// Contact fields should be synced with user data
	assert.Equal(t, user.Spec.GivenName, updatedContact.Spec.GivenName)
	assert.Equal(t, user.Spec.FamilyName, updatedContact.Spec.FamilyName)
}

func TestUserContactController_ContactWithDifferentUserReferenceIsHeld(t *testing.T) {
	scheme := setupUserContactTestScheme()

	user := &iamv1alpha1.User{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-user",
			UID:  "test-user-uid",
		},
		Spec: iamv1alpha1.UserSpec{
			Email:      "test@example.com",
			GivenName:  "Test",
			FamilyName: "User",
		},
		Status: approvedAndVerified(),
	}

	// Pre-existing contact with SubjectRef pointing to another user
	existingContact := &notificationv1alpha1.Contact{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "existing-contact",
			Namespace: testContactNamespace,
		},
		Spec: notificationv1alpha1.ContactSpec{
			Email: "test@example.com",
			SubjectRef: &notificationv1alpha1.SubjectReference{
				APIGroup: iamv1alpha1.SchemeGroupVersion.Group,
				Kind:     "User",
				Name:     "another-user",
			},
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(user, existingContact).
		WithStatusSubresource(&notificationv1alpha1.Contact{}).
		WithStatusSubresource(&iamv1alpha1.User{}).
		WithIndex(&notificationv1alpha1.Contact{}, contactEmailIndexKey, indexContactByEmail).
		WithIndex(&notificationv1alpha1.Contact{}, contactSubjectNameIndexKey, indexContactBySubjectName).
		Build()

	controller := &UserContactController{
		Client:           fakeClient,
		ContactNamespace: testContactNamespace,
	}

	ctx := context.Background()

	result, err := controller.Reconcile(ctx, reconcile.Request{
		NamespacedName: types.NamespacedName{Name: user.Name},
	})
	require.NoError(t, err, "a condition only another object can change is reported, not retried")
	assert.False(t, result.Requeue)

	// Verify the existing contact still points to the other user: the Contact webhook refuses a changed subject
	updatedContact := &notificationv1alpha1.Contact{}
	err = fakeClient.Get(ctx, types.NamespacedName{Name: "existing-contact", Namespace: testContactNamespace}, updatedContact)
	require.NoError(t, err)

	assert.NotNil(t, updatedContact.Spec.SubjectRef)
	assert.Equal(t, "another-user", updatedContact.Spec.SubjectRef.Name, "SubjectRef should stay with the other user")

	// Verify the user reports the held email
	updatedUser := &iamv1alpha1.User{}
	require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Name: user.Name}, updatedUser))
	condition := meta.FindStatusCondition(updatedUser.Status.Conditions, UserContactSyncedCondition)
	require.NotNil(t, condition)
	assert.Equal(t, metav1.ConditionFalse, condition.Status)
	assert.Equal(t, UserContactEmailHeldReason, condition.Reason)
}

func TestUserContactController_CleanupDanglingReferenceOnContactReconcile(t *testing.T) {
	// This test verifies that when a Contact references a User that no longer exists,
	// the SubjectRef is removed during Contact reconciliation.
	scheme := setupUserContactTestScheme()

	// Contact with SubjectRef pointing to a NON-EXISTENT user
	contact := &notificationv1alpha1.Contact{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "orphaned-contact",
			Namespace: testContactNamespace,
		},
		Spec: notificationv1alpha1.ContactSpec{
			Email:      "test@example.com",
			GivenName:  "Test",
			FamilyName: "User",
			SubjectRef: &notificationv1alpha1.SubjectReference{
				APIGroup: iamv1alpha1.SchemeGroupVersion.Group,
				Kind:     "User",
				Name:     "deleted-user", // This user doesn't exist
			},
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(contact). // No user!
		WithStatusSubresource(&notificationv1alpha1.Contact{}).
		WithIndex(&notificationv1alpha1.Contact{}, contactEmailIndexKey, indexContactByEmail).
		WithIndex(&notificationv1alpha1.Contact{}, contactSubjectNameIndexKey, indexContactBySubjectName).
		Build()

	controller := &UserContactController{
		Client:           fakeClient,
		ContactNamespace: testContactNamespace,
	}

	ctx := context.Background()

	// Call ReconcileContact directly
	result, err := controller.ReconcileContact(ctx, reconcile.Request{
		NamespacedName: types.NamespacedName{Name: contact.Name, Namespace: contact.Namespace},
	})
	require.NoError(t, err)
	assert.False(t, result.Requeue)

	// Verify the SubjectRef was removed
	updatedContact := &notificationv1alpha1.Contact{}
	err = fakeClient.Get(ctx, types.NamespacedName{Name: contact.Name, Namespace: testContactNamespace}, updatedContact)
	require.NoError(t, err)

	assert.Nil(t, updatedContact.Spec.SubjectRef, "SubjectRef should be removed when user doesn't exist")
}

func TestUserContactController_SyncEmailOnUserEmailChange(t *testing.T) {
	// This test verifies that when a user's email changes, the contact email is updated
	scheme := setupUserContactTestScheme()

	// User with a NEW email address
	user := &iamv1alpha1.User{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-user",
			UID:  "test-user-uid",
		},
		Spec: iamv1alpha1.UserSpec{
			Email:      "new-email@example.com", // New email
			GivenName:  "Updated",
			FamilyName: "Name",
		},
		Status: approvedAndVerified(),
	}

	// Existing contact with OLD email but SubjectRef pointing to this user
	existingContact := &notificationv1alpha1.Contact{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "user-test-user",
			Namespace: testContactNamespace,
		},
		Spec: notificationv1alpha1.ContactSpec{
			Email: "old-email@example.com", // Old email
			SubjectRef: &notificationv1alpha1.SubjectReference{
				APIGroup: iamv1alpha1.SchemeGroupVersion.Group,
				Kind:     "User",
				Name:     user.Name,
			},
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(user, existingContact).
		WithStatusSubresource(&notificationv1alpha1.Contact{}).
		WithStatusSubresource(&iamv1alpha1.User{}).
		WithIndex(&notificationv1alpha1.Contact{}, contactEmailIndexKey, indexContactByEmail).
		WithIndex(&notificationv1alpha1.Contact{}, contactSubjectNameIndexKey, indexContactBySubjectName).
		Build()

	controller := &UserContactController{
		Client:           fakeClient,
		ContactNamespace: testContactNamespace,
	}

	ctx := context.Background()

	result, err := controller.Reconcile(ctx, reconcile.Request{
		NamespacedName: types.NamespacedName{Name: user.Name},
	})
	require.NoError(t, err)
	assert.False(t, result.Requeue)

	// Verify the contact was updated with the new email
	updatedContact := &notificationv1alpha1.Contact{}
	err = fakeClient.Get(ctx, types.NamespacedName{Name: "user-test-user", Namespace: testContactNamespace}, updatedContact)
	require.NoError(t, err)

	assert.Equal(t, "new-email@example.com", updatedContact.Spec.Email, "Contact email should be updated")
	assert.NotNil(t, updatedContact.Spec.SubjectRef)
	assert.Equal(t, user.Name, updatedContact.Spec.SubjectRef.Name)
}

func TestUserContactController_DeleteUnlinkedContactOnEmailChange(t *testing.T) {
	// This test verifies that when a user changes their email to match an existing
	// unlinked newsletter contact, the unlinked contact is deleted to prevent duplicates.
	scheme := setupUserContactTestScheme()

	// User with a NEW email address that matches an unlinked contact
	user := &iamv1alpha1.User{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-user",
			UID:  "test-user-uid",
		},
		Spec: iamv1alpha1.UserSpec{
			Email:      "newsletter@example.com", // New email that matches unlinked contact
			GivenName:  "Test",
			FamilyName: "User",
		},
		Status: approvedAndVerified(),
	}

	// Existing contact linked to the user with OLD email
	userContact := &notificationv1alpha1.Contact{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "user-test-user",
			Namespace: testContactNamespace,
		},
		Spec: notificationv1alpha1.ContactSpec{
			Email: "old-email@example.com", // Old email
			SubjectRef: &notificationv1alpha1.SubjectReference{
				APIGroup: iamv1alpha1.SchemeGroupVersion.Group,
				Kind:     "User",
				Name:     user.Name,
			},
		},
	}

	// Unlinked newsletter contact with the email the user is changing to
	newsletterContact := &notificationv1alpha1.Contact{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "newsletter-signup",
			Namespace: testContactNamespace,
		},
		Spec: notificationv1alpha1.ContactSpec{
			Email:      "newsletter@example.com", // Same email as user's new email
			GivenName:  "Newsletter",
			FamilyName: "Subscriber",
			// No SubjectRef - this is an unlinked newsletter signup
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(user, userContact, newsletterContact).
		WithStatusSubresource(&notificationv1alpha1.Contact{}).
		WithStatusSubresource(&iamv1alpha1.User{}).
		WithIndex(&notificationv1alpha1.Contact{}, contactEmailIndexKey, indexContactByEmail).
		WithIndex(&notificationv1alpha1.Contact{}, contactSubjectNameIndexKey, indexContactBySubjectName).
		Build()

	controller := &UserContactController{
		Client:           fakeClient,
		ContactNamespace: testContactNamespace,
	}

	ctx := context.Background()

	result, err := controller.Reconcile(ctx, reconcile.Request{
		NamespacedName: types.NamespacedName{Name: user.Name},
	})
	require.NoError(t, err)
	assert.False(t, result.Requeue)

	// Verify the user's contact was updated with the new email
	updatedContact := &notificationv1alpha1.Contact{}
	err = fakeClient.Get(ctx, types.NamespacedName{Name: "user-test-user", Namespace: testContactNamespace}, updatedContact)
	require.NoError(t, err)
	assert.Equal(t, "newsletter@example.com", updatedContact.Spec.Email)

	// Verify the unlinked newsletter contact was deleted
	deletedContact := &notificationv1alpha1.Contact{}
	err = fakeClient.Get(ctx, types.NamespacedName{Name: "newsletter-signup", Namespace: testContactNamespace}, deletedContact)
	assert.True(t, apierrors.IsNotFound(err), "Unlinked newsletter contact should be deleted")
}

func TestUserContactController_UserNotFound(t *testing.T) {
	scheme := setupUserContactTestScheme()

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithIndex(&notificationv1alpha1.Contact{}, contactEmailIndexKey, indexContactByEmail).
		WithIndex(&notificationv1alpha1.Contact{}, contactSubjectNameIndexKey, indexContactBySubjectName).
		Build()

	controller := &UserContactController{
		Client:           fakeClient,
		ContactNamespace: testContactNamespace,
	}

	ctx := context.Background()

	result, err := controller.Reconcile(ctx, reconcile.Request{
		NamespacedName: types.NamespacedName{Name: "non-existent-user"},
	})
	require.NoError(t, err)
	assert.False(t, result.Requeue)
}

func TestUserContactController_UpdateContactInDifferentNamespace(t *testing.T) {
	// This test verifies that the controller finds and updates contacts in any namespace,
	// not just the ContactNamespace configured for creating new contacts.
	scheme := setupUserContactTestScheme()

	user := &iamv1alpha1.User{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-user",
			UID:  "test-user-uid",
		},
		Spec: iamv1alpha1.UserSpec{
			Email:      "test@example.com",
			GivenName:  "Test",
			FamilyName: "User",
		},
		Status: approvedAndVerified(),
	}

	// Pre-existing contact in a DIFFERENT namespace
	differentNamespace := "different-namespace"
	existingContact := &notificationv1alpha1.Contact{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "existing-contact",
			Namespace: differentNamespace,
		},
		Spec: notificationv1alpha1.ContactSpec{
			Email:      "test@example.com",
			GivenName:  "Existing",
			FamilyName: "Contact",
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(user, existingContact).
		WithStatusSubresource(&notificationv1alpha1.Contact{}).
		WithStatusSubresource(&iamv1alpha1.User{}).
		WithIndex(&notificationv1alpha1.Contact{}, contactEmailIndexKey, indexContactByEmail).
		WithIndex(&notificationv1alpha1.Contact{}, contactSubjectNameIndexKey, indexContactBySubjectName).
		Build()

	controller := &UserContactController{
		Client:           fakeClient,
		ContactNamespace: testContactNamespace, // Different from where the contact exists
	}

	ctx := context.Background()

	result, err := controller.Reconcile(ctx, reconcile.Request{
		NamespacedName: types.NamespacedName{Name: user.Name},
	})
	require.NoError(t, err)
	assert.False(t, result.Requeue)

	// Verify the existing contact in the different namespace was updated with SubjectRef
	updatedContact := &notificationv1alpha1.Contact{}
	err = fakeClient.Get(ctx, types.NamespacedName{Name: "existing-contact", Namespace: differentNamespace}, updatedContact)
	require.NoError(t, err)

	assert.NotNil(t, updatedContact.Spec.SubjectRef)
	assert.Equal(t, "User", updatedContact.Spec.SubjectRef.Kind)
	assert.Equal(t, user.Name, updatedContact.Spec.SubjectRef.Name)
}

func TestUserContactController_ContactReconcileWithValidUser(t *testing.T) {
	// This test verifies that ReconcileContact does nothing when the referenced User exists
	scheme := setupUserContactTestScheme()

	user := &iamv1alpha1.User{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-user",
			UID:  "test-user-uid",
		},
		Spec: iamv1alpha1.UserSpec{
			Email: "test@example.com",
		},
		Status: approvedAndVerified(),
	}

	contact := &notificationv1alpha1.Contact{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "user-test-user",
			Namespace: testContactNamespace,
		},
		Spec: notificationv1alpha1.ContactSpec{
			Email: "test@example.com",
			SubjectRef: &notificationv1alpha1.SubjectReference{
				APIGroup: iamv1alpha1.SchemeGroupVersion.Group,
				Kind:     "User",
				Name:     user.Name,
			},
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(user, contact).
		WithIndex(&notificationv1alpha1.Contact{}, contactEmailIndexKey, indexContactByEmail).
		WithIndex(&notificationv1alpha1.Contact{}, contactSubjectNameIndexKey, indexContactBySubjectName).
		Build()

	controller := &UserContactController{
		Client:           fakeClient,
		ContactNamespace: testContactNamespace,
	}

	ctx := context.Background()

	// Call ReconcileContact
	result, err := controller.ReconcileContact(ctx, reconcile.Request{
		NamespacedName: types.NamespacedName{Name: contact.Name, Namespace: contact.Namespace},
	})
	require.NoError(t, err)
	assert.False(t, result.Requeue)

	// Verify the SubjectRef is still present
	updatedContact := &notificationv1alpha1.Contact{}
	err = fakeClient.Get(ctx, types.NamespacedName{Name: contact.Name, Namespace: testContactNamespace}, updatedContact)
	require.NoError(t, err)

	assert.NotNil(t, updatedContact.Spec.SubjectRef, "SubjectRef should remain when user exists")
	assert.Equal(t, user.Name, updatedContact.Spec.SubjectRef.Name)
}

func TestUserContactController_SkipUserBeingDeleted(t *testing.T) {
	// This test verifies that users with DeletionTimestamp are skipped
	scheme := setupUserContactTestScheme()

	now := metav1.Now()
	user := &iamv1alpha1.User{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "test-user",
			UID:               "test-user-uid",
			DeletionTimestamp: &now,
			Finalizers:        []string{"some-other-finalizer"}, // Needs a finalizer to not be garbage collected
		},
		Spec: iamv1alpha1.UserSpec{
			Email: "test@example.com",
		},
		Status: approvedAndVerified(),
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(user).
		WithIndex(&notificationv1alpha1.Contact{}, contactEmailIndexKey, indexContactByEmail).
		WithIndex(&notificationv1alpha1.Contact{}, contactSubjectNameIndexKey, indexContactBySubjectName).
		Build()

	controller := &UserContactController{
		Client:           fakeClient,
		ContactNamespace: testContactNamespace,
	}

	ctx := context.Background()

	result, err := controller.Reconcile(ctx, reconcile.Request{
		NamespacedName: types.NamespacedName{Name: user.Name},
	})
	require.NoError(t, err)
	assert.False(t, result.Requeue)

	// Verify no contact was created
	contactList := &notificationv1alpha1.ContactList{}
	err = fakeClient.List(ctx, contactList)
	require.NoError(t, err)
	assert.Len(t, contactList.Items, 0, "No contact should be created for user being deleted")
}

func newUserContactTestController(t *testing.T, objs ...client.Object) (*UserContactController, client.Client) {
	t.Helper()
	fakeClient := fake.NewClientBuilder().
		WithScheme(setupUserContactTestScheme()).
		WithObjects(objs...).
		WithStatusSubresource(&notificationv1alpha1.Contact{}).
		WithStatusSubresource(&iamv1alpha1.User{}).
		WithIndex(&notificationv1alpha1.Contact{}, contactEmailIndexKey, indexContactByEmail).
		WithIndex(&notificationv1alpha1.Contact{}, contactSubjectNameIndexKey, indexContactBySubjectName).
		WithIndex(&iamv1alpha1.User{}, userContactEmailIndexKey, indexUserByEmail).
		Build()
	return &UserContactController{Client: fakeClient, ContactNamespace: testContactNamespace}, fakeClient
}

func TestUserContactController_NoContactUntilApproved(t *testing.T) {
	for _, state := range []iamv1alpha1.PlatformAccessState{
		"",
		iamv1alpha1.PlatformAccessStatePending,
		iamv1alpha1.PlatformAccessStateSuspended,
	} {
		name := string(state)
		if name == "" {
			name = "Unset"
		}
		t.Run(name, func(t *testing.T) {
			user := &iamv1alpha1.User{
				ObjectMeta: metav1.ObjectMeta{Name: "waiting-user"},
				Spec:       iamv1alpha1.UserSpec{Email: "waiting@example.com"},
				Status:     iamv1alpha1.UserStatus{PlatformAccess: state},
			}
			// A newsletter Contact with the same email is not claimed either.
			newsletter := &notificationv1alpha1.Contact{
				ObjectMeta: metav1.ObjectMeta{Name: "newsletter", Namespace: testContactNamespace},
				Spec:       notificationv1alpha1.ContactSpec{Email: "waiting@example.com"},
			}
			controller, c := newUserContactTestController(t, user, newsletter)
			ctx := context.Background()

			_, err := controller.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: user.Name}})
			require.NoError(t, err)

			contacts := &notificationv1alpha1.ContactList{}
			require.NoError(t, c.List(ctx, contacts))
			require.Len(t, contacts.Items, 1, "no Contact is created for a user that is not approved")
			assert.Nil(t, contacts.Items[0].Spec.SubjectRef, "the newsletter Contact is not linked to a user that is not approved")

			got := &iamv1alpha1.User{}
			require.NoError(t, c.Get(ctx, types.NamespacedName{Name: user.Name}, got))
			cond := meta.FindStatusCondition(got.Status.Conditions, UserContactSyncedCondition)
			require.NotNil(t, cond)
			assert.Equal(t, metav1.ConditionFalse, cond.Status)
			assert.Equal(t, UserContactAwaitingApprovalReason, cond.Reason)
		})
	}
}

func TestUserContactController_DeleteContactOnRejection(t *testing.T) {
	user := &iamv1alpha1.User{
		ObjectMeta: metav1.ObjectMeta{Name: "rejected-user"},
		Spec:       iamv1alpha1.UserSpec{Email: "rejected@example.com"},
		Status:     iamv1alpha1.UserStatus{PlatformAccess: iamv1alpha1.PlatformAccessStateRejected},
	}
	own := &notificationv1alpha1.Contact{
		ObjectMeta: metav1.ObjectMeta{Name: "user-rejected-user", Namespace: testContactNamespace},
		Spec: notificationv1alpha1.ContactSpec{
			Email: "rejected@example.com",
			SubjectRef: &notificationv1alpha1.SubjectReference{
				APIGroup: iamv1alpha1.SchemeGroupVersion.Group, Kind: "User", Name: user.Name,
			},
		},
	}
	unrelated := &notificationv1alpha1.Contact{
		ObjectMeta: metav1.ObjectMeta{Name: "someone-else", Namespace: testContactNamespace},
		Spec:       notificationv1alpha1.ContactSpec{Email: "else@example.com"},
	}
	controller, c := newUserContactTestController(t, user, own, unrelated)
	ctx := context.Background()

	_, err := controller.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: user.Name}})
	require.NoError(t, err)

	err = c.Get(ctx, client.ObjectKeyFromObject(own), &notificationv1alpha1.Contact{})
	assert.True(t, apierrors.IsNotFound(err), "the rejected user's Contact is deleted")
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(unrelated), &notificationv1alpha1.Contact{}))

	got := &iamv1alpha1.User{}
	require.NoError(t, c.Get(ctx, types.NamespacedName{Name: user.Name}, got))
	cond := meta.FindStatusCondition(got.Status.Conditions, UserContactSyncedCondition)
	require.NotNil(t, cond)
	assert.Equal(t, UserContactRemovedReason, cond.Reason)
}

// approvedAndVerified returns the status of a User that gets a Contact.
func approvedAndVerified() iamv1alpha1.UserStatus {
	return iamv1alpha1.UserStatus{
		PlatformAccess:    iamv1alpha1.PlatformAccessStateApproved,
		EmailVerification: iamv1alpha1.EmailVerificationStateVerified,
	}
}

func approvedUser(email string) *iamv1alpha1.User {
	return &iamv1alpha1.User{
		ObjectMeta: metav1.ObjectMeta{Name: "test-user", UID: "test-user-uid"},
		Spec:       iamv1alpha1.UserSpec{Email: email, GivenName: "Test", FamilyName: "User"},
		Status:     approvedAndVerified(),
	}
}

// contactNaming returns a Contact in namespace/name that names userName, or nobody when it is empty.
func contactNaming(userName, namespace, name, email string) *notificationv1alpha1.Contact {
	contact := &notificationv1alpha1.Contact{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec:       notificationv1alpha1.ContactSpec{Email: email, GivenName: "Some", FamilyName: "One"},
	}
	if userName != "" {
		contact.Spec.SubjectRef = &notificationv1alpha1.SubjectReference{
			APIGroup: iamv1alpha1.SchemeGroupVersion.Group, Kind: "User", Name: userName,
		}
	}
	return contact
}

func withUserSynced(contact *notificationv1alpha1.Contact, status metav1.ConditionStatus) *notificationv1alpha1.Contact {
	meta.SetStatusCondition(&contact.Status.Conditions, metav1.Condition{
		Type: ContactUserSyncedCondition, Status: status, Reason: "Test",
	})
	return contact
}

func createdAt(contact *notificationv1alpha1.Contact, unix int64) *notificationv1alpha1.Contact {
	contact.CreationTimestamp = metav1.NewTime(time.Unix(unix, 0))
	return contact
}

func reconcileUserContact(t *testing.T, controller *UserContactController, user *iamv1alpha1.User) {
	t.Helper()
	_, err := controller.Reconcile(context.Background(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(user)})
	require.NoError(t, err)
}

func changeEmail(t *testing.T, c client.Client, user *iamv1alpha1.User, email string) {
	t.Helper()
	got := &iamv1alpha1.User{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(user), got))
	got.Spec.Email = email
	require.NoError(t, c.Update(context.Background(), got))
}

func readContact(t *testing.T, c client.Client, contact *notificationv1alpha1.Contact) *notificationv1alpha1.Contact {
	t.Helper()
	got := &notificationv1alpha1.Contact{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(contact), got))
	return got
}

// requireLinked checks that want is the only Contact linked to the User and that it has the email.
func requireLinked(t *testing.T, c client.Client, want client.ObjectKey, email string) {
	t.Helper()
	contacts := &notificationv1alpha1.ContactList{}
	require.NoError(t, c.List(context.Background(), contacts))
	var linked []client.ObjectKey
	for i := range contacts.Items {
		contact := &contacts.Items[i]
		if meta.IsStatusConditionTrue(contact.Status.Conditions, ContactUserSyncedCondition) {
			linked = append(linked, client.ObjectKeyFromObject(contact))
			assert.Equal(t, email, contact.Spec.Email)
		}
	}
	require.Equal(t, []client.ObjectKey{want}, linked)
}

// Every stray below names the User with someone else's email. It must never become the User's Contact, neither now nor
// after the User's email changes, and its spec must stay as it is.
func TestUserContactController_StrayContactIsNeverTaken(t *testing.T) {
	const strayEmail = "stranger@example.com"
	defaultKey := client.ObjectKey{Namespace: testContactNamespace, Name: "user-test-user"}
	claimedKey := client.ObjectKey{Namespace: "elsewhere", Name: "claimed"}
	real := func() *notificationv1alpha1.Contact {
		return contactNaming("test-user", claimedKey.Namespace, claimedKey.Name, "test@example.com")
	}

	for name, tt := range map[string]struct {
		stray *notificationv1alpha1.Contact
		real  *notificationv1alpha1.Contact // nil when the User has none yet
		want  client.ObjectKey
	}{
		"sorts first, no other Contact": {
			stray: contactNaming("test-user", "a", "a", strayEmail), want: defaultKey,
		},
		"sorts first":  {stray: createdAt(contactNaming("test-user", "a", "a", strayEmail), 1), real: createdAt(real(), 2), want: claimedKey},
		"sorts last":   {stray: createdAt(contactNaming("test-user", "z", "z", strayEmail), 2), real: createdAt(real(), 1), want: claimedKey},
		"not linked":   {stray: withUserSynced(contactNaming("test-user", "a", "a", strayEmail), metav1.ConditionFalse), real: real(), want: claimedKey},
		"default name": {stray: contactNaming("test-user", "a", "user-test-user", strayEmail), real: real(), want: claimedKey},
		"default name, no other Contact": {
			stray: contactNaming("test-user", "a", "user-test-user", strayEmail), want: defaultKey,
		},
		"linked by an older Milo": {
			stray: createdAt(withUserSynced(contactNaming("test-user", "a", "a", strayEmail), metav1.ConditionTrue), 1),
			real:  createdAt(real(), 2), want: claimedKey,
		},
		"default namespace and name": {
			stray: contactNaming("test-user", testContactNamespace, "user-test-user", strayEmail), real: real(), want: claimedKey,
		},
		"holds the default name, no other Contact": {
			stray: withUserSynced(contactNaming("test-user", testContactNamespace, "user-test-user", strayEmail), metav1.ConditionFalse),
			want:  client.ObjectKey{Namespace: testContactNamespace, Name: "user-test-user-2"},
		},
		"holds the default name and names nobody": {
			stray: contactNaming("", testContactNamespace, "user-test-user", strayEmail),
			want:  client.ObjectKey{Namespace: testContactNamespace, Name: "user-test-user-2"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			user := approvedUser("test@example.com")
			objs := []client.Object{user, tt.stray}
			if tt.real != nil {
				objs = append(objs, tt.real)
			}
			controller, c := newUserContactTestController(t, objs...)

			reconcileUserContact(t, controller, user)
			requireLinked(t, c, tt.want, "test@example.com")
			require.Equal(t, tt.stray.Spec, readContact(t, c, tt.stray).Spec)

			changeEmail(t, c, user, "moved@example.com")
			reconcileUserContact(t, controller, user)
			requireLinked(t, c, tt.want, "moved@example.com")
			require.Equal(t, tt.stray.Spec, readContact(t, c, tt.stray).Spec)
		})
	}
}

func TestUserContactController_StrayWithoutConditionIsNotWritten(t *testing.T) {
	user := approvedUser("test@example.com")
	stray := contactNaming(user.Name, "a", "a", "stranger@example.com")
	controller, c := newUserContactTestController(t, user, stray)
	before := readContact(t, c, stray).ResourceVersion
	reconcileUserContact(t, controller, user)
	require.Equal(t, before, readContact(t, c, stray).ResourceVersion)
}

func TestUserContactController_EmailChangeMovesClaimedContact(t *testing.T) {
	user := approvedUser("test@example.com")
	newsletter := contactNaming("", "elsewhere", "newsletter", "Test@Example.com")
	controller, c := newUserContactTestController(t, user, newsletter)
	reconcileUserContact(t, controller, user)
	requireLinked(t, c, client.ObjectKeyFromObject(newsletter), "test@example.com")
	changeEmail(t, c, user, "moved@example.com")
	reconcileUserContact(t, controller, user)
	requireLinked(t, c, client.ObjectKeyFromObject(newsletter), "moved@example.com")
}

func TestUserContactController_ExactlyOneLinked(t *testing.T) {
	linked := func(namespace, name, email string, created int64) *notificationv1alpha1.Contact {
		return createdAt(withUserSynced(contactNaming("test-user", namespace, name, email), metav1.ConditionTrue), created)
	}
	for name, tt := range map[string]struct {
		contacts []*notificationv1alpha1.Contact
		want     client.ObjectKey
	}{
		"neither matches: the default Contact": {
			contacts: []*notificationv1alpha1.Contact{linked("a", "a", "one@example.com", 1), linked(testContactNamespace, "user-test-user", "two@example.com", 2)},
			want:     client.ObjectKey{Namespace: testContactNamespace, Name: "user-test-user"},
		},
		"neither matches: the oldest": {
			contacts: []*notificationv1alpha1.Contact{linked("a", "a", "one@example.com", 2), linked("b", "b", "two@example.com", 1)},
			want:     client.ObjectKey{Namespace: "b", Name: "b"},
		},
		"neither matches, same age: namespace and name": {
			contacts: []*notificationv1alpha1.Contact{linked("a", "b", "one@example.com", 1), linked("a", "a", "two@example.com", 1)},
			want:     client.ObjectKey{Namespace: "a", Name: "a"},
		},
		"both match: the linked one": {
			contacts: []*notificationv1alpha1.Contact{
				createdAt(contactNaming("test-user", "a", "a", "test@example.com"), 1), linked("b", "b", "Test@example.com", 2),
			},
			want: client.ObjectKey{Namespace: "b", Name: "b"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			user := approvedUser("test@example.com")
			objs := []client.Object{user}
			for _, contact := range tt.contacts {
				objs = append(objs, contact)
			}
			controller, c := newUserContactTestController(t, objs...)
			reconcileUserContact(t, controller, user)
			requireLinked(t, c, tt.want, "test@example.com")
			for _, contact := range tt.contacts {
				got := readContact(t, c, contact)
				if client.ObjectKeyFromObject(contact) == tt.want {
					continue
				}
				require.Equal(t, contact.Spec, got.Spec)
				if cond := meta.FindStatusCondition(got.Status.Conditions, ContactUserSyncedCondition); cond != nil {
					require.Equal(t, ContactUserNotLinkedReason, cond.Reason)
					require.NotContains(t, cond.Message, "@")
				}
			}
		})
	}
}

func TestUserContactController_NewsletterWithSameEmail(t *testing.T) {
	t.Run("an ordinary reconcile deletes none", func(t *testing.T) {
		user := approvedUser("test@example.com")
		own := contactNaming(user.Name, testContactNamespace, "user-test-user", "test@example.com")
		newsletter := contactNaming("", testContactNamespace, "newsletter", "Test@Example.com")
		controller, c := newUserContactTestController(t, user, own, newsletter)
		reconcileUserContact(t, controller, user)
		readContact(t, c, newsletter)
	})
	t.Run("a move deletes one with the own Contact's name in another namespace", func(t *testing.T) {
		user := approvedUser("test@example.com")
		own := contactNaming(user.Name, testContactNamespace, "user-test-user", "old@example.com")
		newsletter := contactNaming("", "elsewhere", "user-test-user", "Test@Example.com")
		controller, c := newUserContactTestController(t, user, own, newsletter)
		reconcileUserContact(t, controller, user)
		require.True(t, apierrors.IsNotFound(c.Get(context.Background(), client.ObjectKeyFromObject(newsletter), &notificationv1alpha1.Contact{})))
		requireLinked(t, c, client.ObjectKeyFromObject(own), "test@example.com")
	})
	t.Run("the oldest of several is claimed", func(t *testing.T) {
		user := approvedUser("test@example.com")
		younger := createdAt(contactNaming("", "a", "a", "test@example.com"), 2)
		older := createdAt(contactNaming("", "b", "b", "TEST@example.com"), 1)
		controller, c := newUserContactTestController(t, user, younger, older)
		reconcileUserContact(t, controller, user)
		requireLinked(t, c, client.ObjectKeyFromObject(older), "test@example.com")
	})
	t.Run("none is claimed when another subject holds the email", func(t *testing.T) {
		user := approvedUser("test@example.com")
		newsletter := createdAt(contactNaming("", "a", "a", "test@example.com"), 1)
		held := createdAt(contactNaming("other-user", "b", "b", "TEST@example.com"), 2)
		controller, c := newUserContactTestController(t, user, newsletter, held)
		reconcileUserContact(t, controller, user)
		require.Nil(t, readContact(t, c, newsletter).Spec.SubjectRef)
		got := &iamv1alpha1.User{}
		require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(user), got))
		require.Equal(t, UserContactEmailHeldReason, meta.FindStatusCondition(got.Status.Conditions, UserContactSyncedCondition).Reason)
	})
}

func TestUserContactController_StatusWriteKeepsOtherConditions(t *testing.T) {
	user := approvedUser("test@example.com")
	contact := contactNaming(user.Name, testContactNamespace, "user-test-user", "test@example.com")
	controller, c := newUserContactTestController(t, user, contact)
	stale := readContact(t, c, contact)

	// The email provider's controller writes its condition after this controller read the Contact.
	provider := readContact(t, c, contact)
	meta.SetStatusCondition(&provider.Status.Conditions, metav1.Condition{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Test"})
	require.NoError(t, c.Status().Update(context.Background(), provider))

	err := controller.setContactUserSynced(context.Background(), stale, metav1.ConditionTrue, ContactUserSyncedReason, "")
	require.True(t, apierrors.IsConflict(err), "got %v", err)

	reconcileUserContact(t, controller, user)
	got := readContact(t, c, contact)
	require.True(t, meta.IsStatusConditionTrue(got.Status.Conditions, "Ready"))
	require.True(t, meta.IsStatusConditionTrue(got.Status.Conditions, ContactUserSyncedCondition))
}

func TestUserContactController_FindUsersWaitingForContact(t *testing.T) {
	user := approvedUser("test@example.com")
	for name, tt := range map[string]struct {
		contact *notificationv1alpha1.Contact
		want    int
	}{
		"names nobody":              {contactNaming("", "a", "a", " Test@example.com"), 1},
		"names another User":        {contactNaming("other-user", "a", "a", "test@example.com"), 1},
		"names the User, unlinked":  {contactNaming(user.Name, "a", "a", "test@example.com"), 1},
		"names the User, linked":    {withUserSynced(contactNaming(user.Name, "a", "a", "test@example.com"), metav1.ConditionTrue), 0},
		"another email, unlinked":   {contactNaming(user.Name, "a", "a", "stranger@example.com"), 0},
		"names the User, now False": {withUserSynced(contactNaming(user.Name, "a", "a", "test@example.com"), metav1.ConditionFalse), 1},
	} {
		t.Run(name, func(t *testing.T) {
			controller, _ := newUserContactTestController(t, user.DeepCopy())
			require.Len(t, controller.findUsersWaitingForContact(context.Background(), tt.contact), tt.want)
		})
	}
}

var unapprovedStates = map[string]iamv1alpha1.PlatformAccessState{
	"unset":     "",
	"pending":   iamv1alpha1.PlatformAccessStatePending,
	"suspended": iamv1alpha1.PlatformAccessStateSuspended,
}

// unprovenStates are the values of status.emailVerification that do not prove the User's email. It is empty until
// zitadel-provider first writes it.
var unprovenStates = map[string]iamv1alpha1.EmailVerificationState{
	"Unset":      "",
	"Unverified": iamv1alpha1.EmailVerificationStateUnverified,
}

func setEmailVerification(t *testing.T, c client.Client, user *iamv1alpha1.User, state iamv1alpha1.EmailVerificationState) {
	t.Helper()
	got := &iamv1alpha1.User{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(user), got))
	got.Status.EmailVerification = state
	require.NoError(t, c.Status().Update(context.Background(), got))
}

func requireReason(t *testing.T, c client.Client, user *iamv1alpha1.User, reason string) {
	t.Helper()
	got := &iamv1alpha1.User{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(user), got))
	cond := meta.FindStatusCondition(got.Status.Conditions, UserContactSyncedCondition)
	require.NotNil(t, cond)
	require.Equal(t, reason, cond.Reason)
}

func TestUserContactController_UnverifiedUserGetsNoContact(t *testing.T) {
	for name, state := range unprovenStates {
		t.Run(name, func(t *testing.T) {
			user := approvedUser("test@example.com")
			user.Status.EmailVerification = state
			controller, c := newUserContactTestController(t, user)

			reconcileUserContact(t, controller, user)
			requireReason(t, c, user, UserContactAwaitingVerificationReason)
			contacts := &notificationv1alpha1.ContactList{}
			require.NoError(t, c.List(context.Background(), contacts))
			require.Empty(t, contacts.Items)

			setEmailVerification(t, c, user, iamv1alpha1.EmailVerificationStateVerified)
			reconcileUserContact(t, controller, user)
			requireReason(t, c, user, UserContactSyncedReason)
			requireLinked(t, c, client.ObjectKey{Namespace: testContactNamespace, Name: "user-test-user"}, "test@example.com")
		})
	}
}

func TestUserContactController_UnverifiedUserClaimsNoContact(t *testing.T) {
	for name, state := range unprovenStates {
		t.Run(name, func(t *testing.T) {
			user := approvedUser("test@example.com")
			user.Status.EmailVerification = state
			newsletter := contactNaming("", "elsewhere", "newsletter", "test@example.com")
			controller, c := newUserContactTestController(t, user, newsletter)
			before := readContact(t, c, newsletter)

			reconcileUserContact(t, controller, user)
			requireReason(t, c, user, UserContactAwaitingVerificationReason)
			require.Equal(t, before, readContact(t, c, newsletter))

			setEmailVerification(t, c, user, iamv1alpha1.EmailVerificationStateVerified)
			reconcileUserContact(t, controller, user)
			requireLinked(t, c, client.ObjectKeyFromObject(newsletter), "test@example.com")
		})
	}
}

// The User's Contact stays where it was, and the one that already has the new email is not deleted, until the email is
// verified.
func TestUserContactController_EmailChangeWaitsForVerification(t *testing.T) {
	for name, state := range unprovenStates {
		t.Run(name, func(t *testing.T) {
			user := approvedUser("test@example.com")
			newsletter := contactNaming("", "elsewhere", "newsletter", "moved@example.com")
			controller, c := newUserContactTestController(t, user, newsletter)
			reconcileUserContact(t, controller, user)
			own := client.ObjectKey{Namespace: testContactNamespace, Name: "user-test-user"}
			requireLinked(t, c, own, "test@example.com")

			setEmailVerification(t, c, user, state)
			changeEmail(t, c, user, "moved@example.com")
			reconcileUserContact(t, controller, user)
			requireReason(t, c, user, UserContactAwaitingVerificationReason)
			requireLinked(t, c, own, "test@example.com")
			require.Equal(t, newsletter.Spec, readContact(t, c, newsletter).Spec)

			setEmailVerification(t, c, user, iamv1alpha1.EmailVerificationStateVerified)
			reconcileUserContact(t, controller, user)
			requireLinked(t, c, own, "moved@example.com")
			err := c.Get(context.Background(), client.ObjectKeyFromObject(newsletter), &notificationv1alpha1.Contact{})
			require.True(t, apierrors.IsNotFound(err), "got %v", err)
		})
	}
}

func TestUserContactController_UnverifiedUserKeepsItsContact(t *testing.T) {
	for name, state := range unprovenStates {
		t.Run(name, func(t *testing.T) {
			user := approvedUser("test@example.com")
			user.Status.EmailVerification = state
			own := contactNaming(user.Name, "elsewhere", "own", "test@example.com")
			controller, c := newUserContactTestController(t, user, own)

			reconcileUserContact(t, controller, user)
			requireReason(t, c, user, UserContactAwaitingVerificationReason)
			requireLinked(t, c, client.ObjectKeyFromObject(own), "test@example.com")
			require.Equal(t, own.Spec, readContact(t, c, own).Spec, "the names are not synced either")
		})
	}
}

func TestUserContactController_RejectionDeletesContactOfUnverifiedUser(t *testing.T) {
	for name, state := range unprovenStates {
		t.Run(name, func(t *testing.T) {
			user := approvedUser("test@example.com")
			user.Status.PlatformAccess = iamv1alpha1.PlatformAccessStateRejected
			user.Status.EmailVerification = state
			own := contactNaming(user.Name, "elsewhere", "own", "test@example.com")
			controller, c := newUserContactTestController(t, user, own)
			reconcileUserContact(t, controller, user)
			requireReason(t, c, user, UserContactRemovedReason)
			err := c.Get(context.Background(), client.ObjectKeyFromObject(own), &notificationv1alpha1.Contact{})
			require.True(t, apierrors.IsNotFound(err), "got %v", err)
		})
	}
}

func requireAwaitingApproval(t *testing.T, c client.Client, user *iamv1alpha1.User) {
	t.Helper()
	got := &iamv1alpha1.User{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(user), got))
	cond := meta.FindStatusCondition(got.Status.Conditions, UserContactSyncedCondition)
	require.NotNil(t, cond)
	require.Equal(t, metav1.ConditionFalse, cond.Status)
	require.Equal(t, UserContactAwaitingApprovalReason, cond.Reason)
}

// A Contact marked while the User waits is still the User's when the email changes before approval.
func TestUserContactController_UnapprovedUserKeepsItsContact(t *testing.T) {
	for name, state := range unapprovedStates {
		t.Run(name, func(t *testing.T) {
			user := approvedUser("test@example.com")
			user.Status.PlatformAccess = state
			own := contactNaming(user.Name, "elsewhere", "own", "Test@example.com")
			stray := withUserSynced(contactNaming(user.Name, "a", "a", "stranger@example.com"), metav1.ConditionTrue)
			controller, c := newUserContactTestController(t, user, own, stray)

			reconcileUserContact(t, controller, user)
			requireLinked(t, c, client.ObjectKeyFromObject(own), "Test@example.com")
			require.Equal(t, own.Spec, readContact(t, c, own).Spec)
			require.Equal(t, stray.Spec, readContact(t, c, stray).Spec)
			requireAwaitingApproval(t, c, user)

			changeEmail(t, c, user, "moved@example.com")
			reconcileUserContact(t, controller, user)
			require.Equal(t, own.Spec, readContact(t, c, own).Spec, "a Contact moves only once the User is approved")

			got := &iamv1alpha1.User{}
			require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(user), got))
			got.Status.PlatformAccess = iamv1alpha1.PlatformAccessStateApproved
			require.NoError(t, c.Status().Update(context.Background(), got))
			reconcileUserContact(t, controller, user)
			requireLinked(t, c, client.ObjectKeyFromObject(own), "moved@example.com")
			contacts := &notificationv1alpha1.ContactList{}
			require.NoError(t, c.List(context.Background(), contacts))
			require.Len(t, contacts.Items, 2, "no further Contact")
		})
	}
}

func TestUserContactController_UnapprovedUserMismatchedContactUntouched(t *testing.T) {
	for name, state := range unapprovedStates {
		for contactName, namespace := range map[string]string{"a": "a", "user-test-user": testContactNamespace} {
			t.Run(name+"/"+contactName, func(t *testing.T) {
				user := approvedUser("test@example.com")
				user.Status.PlatformAccess = state
				stray := contactNaming(user.Name, namespace, contactName, "stranger@example.com")
				controller, c := newUserContactTestController(t, user, stray)
				before := readContact(t, c, stray)
				reconcileUserContact(t, controller, user)
				require.Equal(t, before, readContact(t, c, stray))
				contacts := &notificationv1alpha1.ContactList{}
				require.NoError(t, c.List(context.Background(), contacts))
				require.Len(t, contacts.Items, 1)
				requireAwaitingApproval(t, c, user)
			})
		}
	}
}
