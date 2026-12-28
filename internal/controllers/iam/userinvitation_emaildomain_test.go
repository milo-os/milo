package iam

import (
	"context"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	iamv1alpha1 "go.miloapis.com/milo/pkg/apis/iam/v1alpha1"
	resourcemanagerv1alpha1 "go.miloapis.com/milo/pkg/apis/resourcemanager/v1alpha1"
)

func TestUserInvitationController_DeleteReplacedEmailDomainOffers(t *testing.T) {
	const (
		pending  = iamv1alpha1.UserInvitationStatePending
		accepted = iamv1alpha1.UserInvitationStateAccepted
		declined = iamv1alpha1.UserInvitationStateDeclined
	)
	past, future := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)

	offer := func(state iamv1alpha1.UserInvitationStateType) *iamv1alpha1.UserInvitation {
		ui := domainOffer("offer", "jane@example.com", "example.com", state)
		ui.UID = types.UID("offer-uid")
		return ui
	}
	direct := func(state iamv1alpha1.UserInvitationStateType, expiry time.Time) *iamv1alpha1.UserInvitation {
		return &iamv1alpha1.UserInvitation{
			ObjectMeta: metav1.ObjectMeta{Name: "direct", Namespace: domainJoiningOrgNamespace, UID: types.UID("direct-uid")},
			Spec: iamv1alpha1.UserInvitationSpec{
				OrganizationRef: resourcemanagerv1alpha1.OrganizationReference{Name: "acme"},
				Email:           "Jane@example.com",
				State:           state,
				ExpirationDate:  &metav1.Time{Time: expiry},
			},
		}
	}
	otherOrg := direct(pending, future)
	otherOrg.Namespace = "organization-other"
	otherPerson := direct(pending, future)
	otherPerson.Spec.Email = "john@example.com"
	deleting := direct(pending, future)
	deleting.DeletionTimestamp = &metav1.Time{Time: past}
	deleting.Finalizers = []string{"test/finalizer"}

	for name, tc := range map[string]struct {
		offer, direct  *iamv1alpha1.UserInvitation
		reconcileOffer bool
		wantReplaced   bool
		wantDeleted    bool
	}{
		"live direct invitation": {
			offer: offer(pending), direct: direct(pending, future), wantDeleted: true,
		},
		"direct invitation accepted straight away": {
			offer: offer(pending), direct: direct(accepted, future), wantDeleted: true,
		},
		"offer reconciled after the direct invitation": {
			offer: offer(pending), direct: direct(pending, future), reconcileOffer: true, wantReplaced: true, wantDeleted: true,
		},
		"accepted offer":                       {offer: offer(accepted), direct: direct(pending, future)},
		"declined offer":                       {offer: offer(declined), direct: direct(pending, future)},
		"expired direct invitation":            {offer: offer(pending), direct: direct(pending, past), reconcileOffer: true},
		"declined direct invitation":           {offer: offer(pending), direct: direct(declined, future)},
		"direct invitation being deleted":      {offer: offer(pending), direct: deleting, reconcileOffer: true},
		"direct invitation to another org":     {offer: offer(pending), direct: otherOrg},
		"direct invitation for another person": {offer: offer(pending), direct: otherPerson},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			c := fake.NewClientBuilder().WithScheme(getTestScheme()).
				WithObjects(tc.offer, tc.direct.DeepCopy()).
				WithIndex(&iamv1alpha1.UserInvitation{}, userEmailIndexKey, func(obj client.Object) []string {
					return []string{strings.ToLower(obj.(*iamv1alpha1.UserInvitation).Spec.Email)}
				}).
				Build()

			ui := tc.direct
			if tc.reconcileOffer {
				ui = tc.offer
			}
			replaced, err := (&UserInvitationController{Client: c}).deleteReplacedEmailDomainOffers(ctx, ui)
			if err != nil {
				t.Fatalf("deleteReplacedEmailDomainOffers: %v", err)
			}
			if replaced != tc.wantReplaced {
				t.Errorf("replaced = %v, want %v", replaced, tc.wantReplaced)
			}

			err = c.Get(ctx, client.ObjectKeyFromObject(tc.offer), &iamv1alpha1.UserInvitation{})
			if deleted := err != nil; deleted != tc.wantDeleted {
				t.Errorf("offer deleted = %v (%v), want %v", deleted, err, tc.wantDeleted)
			}
			if err := c.Get(ctx, client.ObjectKeyFromObject(tc.direct), &iamv1alpha1.UserInvitation{}); err != nil {
				t.Errorf("direct invitation: %v", err)
			}
		})
	}
}
