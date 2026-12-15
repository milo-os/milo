package v1alpha1

import (
	"testing"

	authenticationv1 "k8s.io/api/authentication/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	iamv1alpha1 "go.miloapis.com/milo/pkg/apis/iam/v1alpha1"
	resourcemanagerv1alpha1 "go.miloapis.com/milo/pkg/apis/resourcemanager/v1alpha1"
)

const (
	personalOrgOwnerName = "owner"
	personalOrgOwnerUID  = types.UID("owner-uid")
)

func personalOrganization(owners ...metav1.OwnerReference) *resourcemanagerv1alpha1.Organization {
	return &resourcemanagerv1alpha1.Organization{
		ObjectMeta: metav1.ObjectMeta{Name: "personal-org-1234", OwnerReferences: owners},
		Spec:       resourcemanagerv1alpha1.OrganizationSpec{Type: resourcemanagerv1alpha1.OrganizationTypePersonal},
	}
}

func userOwnerReference(name string, uid types.UID) metav1.OwnerReference {
	controller := true
	return metav1.OwnerReference{
		APIVersion: iamv1alpha1.SchemeGroupVersion.String(),
		Kind:       "User",
		Name:       name,
		UID:        uid,
		Controller: &controller,
	}
}

func owningUser(mutate func(*iamv1alpha1.User)) *iamv1alpha1.User {
	user := &iamv1alpha1.User{ObjectMeta: metav1.ObjectMeta{Name: personalOrgOwnerName, UID: personalOrgOwnerUID}}
	if mutate != nil {
		mutate(user)
	}
	return user
}

func deletingUser(user *iamv1alpha1.User) {
	now := metav1.Now()
	user.DeletionTimestamp = &now
	user.Finalizers = []string{"iam.miloapis.com/test"}
}

func TestOrganizationValidator_ValidateDelete_PersonalOrganization(t *testing.T) {
	owner := userOwnerReference(personalOrgOwnerName, personalOrgOwnerUID)
	standard := &resourcemanagerv1alpha1.Organization{ObjectMeta: metav1.ObjectMeta{Name: "acme"}}
	nonControllerOwner := userOwnerReference(personalOrgOwnerName, personalOrgOwnerUID)
	nonControllerOwner.Controller = nil

	tests := map[string]struct {
		org         *resourcemanagerv1alpha1.Organization
		users       []client.Object
		groups      []string
		wantRefused bool
	}{
		"allows deleting an organization no user owns": {
			org:   standard,
			users: []client.Object{owningUser(nil)},
		},
		"allows deleting an organization a user owns without controlling it": {
			org:   personalOrganization(nonControllerOwner),
			users: []client.Object{owningUser(nil)},
		},
		"refuses deleting a personal organization while its user exists": {
			org:         personalOrganization(owner),
			users:       []client.Object{owningUser(nil)},
			wantRefused: true,
		},
		"allows deleting a personal organization whose user is being deleted": {
			org:   personalOrganization(owner),
			users: []client.Object{owningUser(deletingUser)},
		},
		"allows deleting a personal organization whose user is gone": {
			org: personalOrganization(owner),
		},
		"allows deleting a personal organization whose user was replaced": {
			org:   personalOrganization(owner),
			users: []client.Object{owningUser(func(u *iamv1alpha1.User) { u.UID = "new-uid" })},
		},
		"allows the platform to delete a personal organization": {
			org:    personalOrganization(owner),
			users:  []client.Object{owningUser(nil)},
			groups: []string{"system:masters"},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			reader := fake.NewClientBuilder().WithScheme(getWebhookTestScheme()).WithObjects(tc.users...).Build()
			validator := &OrganizationValidator{apiReader: reader}
			ctx := organizationAdmissionContext(t, authenticationv1.UserInfo{Username: "someone", UID: "someone", Groups: tc.groups})

			_, err := validator.ValidateDelete(ctx, tc.org)
			if !tc.wantRefused {
				if err != nil {
					t.Fatalf("ValidateDelete() error = %v, want nil", err)
				}
				return
			}
			if !apierrors.IsForbidden(err) {
				t.Fatalf("ValidateDelete() error = %v, want Forbidden", err)
			}
		})
	}
}

func TestOrganizationValidator_ValidateUpdate_PersonalOrganizationOwner(t *testing.T) {
	owner := userOwnerReference(personalOrgOwnerName, personalOrgOwnerUID)
	other := userOwnerReference("other", "other-uid")

	tests := map[string]struct {
		oldOrg      *resourcemanagerv1alpha1.Organization
		newOrg      *resourcemanagerv1alpha1.Organization
		users       []client.Object
		groups      []string
		wantRefused bool
	}{
		"allows an update that keeps the owning user": {
			oldOrg: personalOrganization(owner),
			newOrg: personalOrganization(owner),
			users:  []client.Object{owningUser(nil)},
		},
		"refuses removing the owning user": {
			oldOrg:      personalOrganization(owner),
			newOrg:      personalOrganization(),
			users:       []client.Object{owningUser(nil)},
			wantRefused: true,
		},
		"refuses changing the owning user": {
			oldOrg:      personalOrganization(owner),
			newOrg:      personalOrganization(other),
			users:       []client.Object{owningUser(nil)},
			wantRefused: true,
		},
		"refuses renaming the owning user while it is live": {
			oldOrg:      personalOrganization(owner),
			newOrg:      personalOrganization(userOwnerReference("other", personalOrgOwnerUID)),
			users:       []client.Object{owningUser(nil)},
			wantRefused: true,
		},
		"allows removing the owning user while it is being deleted": {
			oldOrg: personalOrganization(owner),
			newOrg: personalOrganization(),
			users:  []client.Object{owningUser(deletingUser)},
		},
		"allows removing an owning user that is gone": {
			oldOrg: personalOrganization(owner),
			newOrg: personalOrganization(),
		},
		"allows the platform to remove the owning user": {
			oldOrg: personalOrganization(owner),
			newOrg: personalOrganization(),
			users:  []client.Object{owningUser(nil)},
			groups: []string{"system:masters"},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			withFeatureGate(t, false)
			reader := fake.NewClientBuilder().WithScheme(getWebhookTestScheme()).WithObjects(tc.users...).Build()
			validator := &OrganizationValidator{client: reader, apiReader: reader}
			ctx := organizationAdmissionContext(t, authenticationv1.UserInfo{Username: "someone", UID: "someone", Groups: tc.groups})

			_, err := validator.ValidateUpdate(ctx, tc.oldOrg, tc.newOrg)
			if !tc.wantRefused {
				if err != nil {
					t.Fatalf("ValidateUpdate() error = %v, want nil", err)
				}
				return
			}
			if !apierrors.IsInvalid(err) {
				t.Fatalf("ValidateUpdate() error = %v, want Invalid", err)
			}
		})
	}
}
