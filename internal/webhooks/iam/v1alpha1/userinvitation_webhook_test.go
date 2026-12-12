package v1alpha1

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"go.miloapis.com/milo/internal/emaildomain"
	iamv1alpha1 "go.miloapis.com/milo/pkg/apis/iam/v1alpha1"
	resourcemanagerv1alpha1 "go.miloapis.com/milo/pkg/apis/resourcemanager/v1alpha1"
	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

func TestUserInvitationMutator_Default(t *testing.T) {
	// Prepare basic UserInvitation with no InvitedBy
	ui := &iamv1alpha1.UserInvitation{
		ObjectMeta: metav1.ObjectMeta{Name: "invite-user"},
		Spec: iamv1alpha1.UserInvitationSpec{
			Email: "invitee@example.com",
			State: "Pending",
		},
	}

	// Create admission request context with authenticated user
	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			UserInfo: authenticationv1.UserInfo{Username: "requester", UID: "requester"},
		},
	}
	ctx := admission.NewContextWithRequest(context.Background(), req)

	// Build a fake client containing the inviter User so the mutator's lookup succeeds.
	inviterUser := &iamv1alpha1.User{
		ObjectMeta: metav1.ObjectMeta{Name: "requester", UID: "requester"},
	}
	fakeClient := fake.NewClientBuilder().WithScheme(runtimeScheme).WithObjects(inviterUser).Build()

	mutator := &UserInvitationMutator{client: fakeClient}
	assert.NoError(t, mutator.Default(ctx, ui))

	// Check that InvitedBy has been populated correctly
	assert.Equal(t, "requester", ui.Spec.InvitedBy.Name, "invitedBy should be set to the requester username")
}

func TestUserInvitationMutator_Default_ExpirationDate(t *testing.T) {
	explicit := metav1.NewTime(time.Now().UTC().Add(24 * time.Hour).Truncate(time.Second))
	inviterUser := &iamv1alpha1.User{ObjectMeta: metav1.ObjectMeta{Name: "requester", UID: "requester"}}
	mutator := &UserInvitationMutator{client: fake.NewClientBuilder().WithScheme(runtimeScheme).WithObjects(inviterUser).Build()}

	tests := map[string]struct {
		labels      map[string]string
		expiry      *metav1.Time
		userInfo    authenticationv1.UserInfo
		wantDefault bool
		wantExpiry  *metav1.Time
	}{
		"defaults an absent expiration date": {
			userInfo:    authenticationv1.UserInfo{Username: "requester", UID: "requester"},
			wantDefault: true,
		},
		"keeps an explicit expiration date": {
			expiry:     &explicit,
			userInfo:   authenticationv1.UserInfo{Username: "requester", UID: "requester"},
			wantExpiry: &explicit,
		},
		"defaults an absent expiration date for the platform": {
			userInfo:    authenticationv1.UserInfo{Username: "admin", Groups: []string{systemMastersGroup}},
			wantDefault: true,
		},
		"leaves an email domain offer without an expiration date": {
			labels: map[string]string{
				emaildomain.JoinMethodLabel:  emaildomain.JoinMethodEmailDomain,
				emaildomain.EmailDomainLabel: "example.com",
			},
			userInfo: authenticationv1.UserInfo{Username: "admin", Groups: []string{systemMastersGroup}},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			ui := &iamv1alpha1.UserInvitation{
				ObjectMeta: metav1.ObjectMeta{Name: "invite-user", Labels: tc.labels},
				Spec: iamv1alpha1.UserInvitationSpec{
					Email:          "invitee@example.com",
					State:          iamv1alpha1.UserInvitationStatePending,
					ExpirationDate: tc.expiry,
				},
			}
			ctx := admission.NewContextWithRequest(context.Background(), admission.Request{
				AdmissionRequest: admissionv1.AdmissionRequest{UserInfo: tc.userInfo},
			})

			before := time.Now().UTC().Truncate(time.Second)
			assert.NoError(t, mutator.Default(ctx, ui))

			switch {
			case tc.wantDefault:
				if assert.NotNil(t, ui.Spec.ExpirationDate) {
					assert.WithinRange(t, ui.Spec.ExpirationDate.Time,
						before.Add(userInvitationDefaultLifetime), time.Now().UTC().Add(userInvitationDefaultLifetime))
				}
			case tc.wantExpiry != nil:
				assert.True(t, tc.wantExpiry.Equal(ui.Spec.ExpirationDate), "expirationDate = %v, want %v", ui.Spec.ExpirationDate, tc.wantExpiry)
			default:
				assert.Nil(t, ui.Spec.ExpirationDate)
			}
		})
	}
}

// TestUserInvitationValidator_ValidateCreate covers expiration date validation.
func TestUserInvitationValidator_ValidateCreate(t *testing.T) {
	now := time.Now().UTC()
	past := metav1.NewTime(now.Add(-1 * time.Hour))
	future := metav1.NewTime(now.Add(1 * time.Hour))
	withinLimit := metav1.NewTime(now.Add(userInvitationMaxLifetime - time.Hour))
	beyondLimit := metav1.NewTime(now.Add(userInvitationMaxLifetime + time.Hour))

	tests := map[string]struct {
		existing       []client.Object
		invitation     *iamv1alpha1.UserInvitation
		expectError    bool
		errorSubstring string
	}{
		"valid when expirationDate is nil": {
			invitation: &iamv1alpha1.UserInvitation{
				ObjectMeta: metav1.ObjectMeta{Name: "no-expiration"},
				Spec: iamv1alpha1.UserInvitationSpec{
					Email:           "abc@example.com",
					State:           "Pending",
					OrganizationRef: resourcemanagerv1alpha1.OrganizationReference{Name: "testorg"},
				},
			},
			expectError: false,
		},
		"valid when expirationDate is in the future": {
			invitation: &iamv1alpha1.UserInvitation{
				ObjectMeta: metav1.ObjectMeta{Name: "future-expiration"},
				Spec: iamv1alpha1.UserInvitationSpec{
					Email:           "future@example.com",
					State:           "Pending",
					ExpirationDate:  &future,
					OrganizationRef: resourcemanagerv1alpha1.OrganizationReference{Name: "testorg"},
				},
			},
			expectError: false,
		},
		"error when expirationDate is in the past": {
			invitation: &iamv1alpha1.UserInvitation{
				ObjectMeta: metav1.ObjectMeta{Name: "past-expiration"},
				Spec: iamv1alpha1.UserInvitationSpec{
					Email:           "past@example.com",
					State:           "Pending",
					ExpirationDate:  &past,
					OrganizationRef: resourcemanagerv1alpha1.OrganizationReference{Name: "testorg"},
				},
			},
			expectError:    true,
			errorSubstring: "expirationDate must be in the future",
		},
		"valid when expirationDate is just within the maximum lifetime": {
			invitation: &iamv1alpha1.UserInvitation{
				ObjectMeta: metav1.ObjectMeta{Name: "within-limit"},
				Spec: iamv1alpha1.UserInvitationSpec{
					Email:           "within@example.com",
					State:           "Pending",
					ExpirationDate:  &withinLimit,
					OrganizationRef: resourcemanagerv1alpha1.OrganizationReference{Name: "testorg"},
				},
			},
			expectError: false,
		},
		"error when expirationDate is beyond the maximum lifetime": {
			invitation: &iamv1alpha1.UserInvitation{
				ObjectMeta: metav1.ObjectMeta{Name: "beyond-limit"},
				Spec: iamv1alpha1.UserInvitationSpec{
					Email:           "beyond@example.com",
					State:           "Pending",
					ExpirationDate:  &beyondLimit,
					OrganizationRef: resourcemanagerv1alpha1.OrganizationReference{Name: "testorg"},
				},
			},
			expectError:    true,
			errorSubstring: "expirationDate must be within 30 days from now",
		},
		"error when organizationRef is not set": {
			invitation: &iamv1alpha1.UserInvitation{
				ObjectMeta: metav1.ObjectMeta{Name: "no-organization"},
				Spec: iamv1alpha1.UserInvitationSpec{
					Email: "no-org@example.com",
					State: "Pending",
				},
			},
			expectError:    true,
			errorSubstring: "organizationRef must be the same as the requesting user's organization",
		},
		"error when organizationRef is not in the same namespace": {
			invitation: &iamv1alpha1.UserInvitation{
				ObjectMeta: metav1.ObjectMeta{Name: "no-organization"},
				Spec: iamv1alpha1.UserInvitationSpec{
					Email:           "no-org@example.com",
					State:           "Pending",
					OrganizationRef: resourcemanagerv1alpha1.OrganizationReference{Name: "testorg-1"},
				},
			},
			expectError:    true,
			errorSubstring: "organizationRef must be the same as the requesting user's organization",
		},
		"error when duplicate invitation exists": {
			invitation: &iamv1alpha1.UserInvitation{
				ObjectMeta: metav1.ObjectMeta{Name: "duplicate-invitation"},
				Spec: iamv1alpha1.UserInvitationSpec{
					Email:           "duplicate@example.com",
					State:           "Pending",
					OrganizationRef: resourcemanagerv1alpha1.OrganizationReference{Name: "testorg"},
				},
			},
			existing: []client.Object{
				&iamv1alpha1.UserInvitation{
					ObjectMeta: metav1.ObjectMeta{Name: "existing-invitation"},
					Spec: iamv1alpha1.UserInvitationSpec{
						Email:           "duplicate@example.com",
						State:           "Pending",
						OrganizationRef: resourcemanagerv1alpha1.OrganizationReference{Name: "testorg"},
					},
				},
			},
			expectError:    true,
			errorSubstring: "organizationRef",
		},
		"error when existing invitation is live pending with a future expiration": {
			invitation: &iamv1alpha1.UserInvitation{
				ObjectMeta: metav1.ObjectMeta{Name: "duplicate-invitation"},
				Spec: iamv1alpha1.UserInvitationSpec{
					Email:           "duplicate@example.com",
					State:           "Pending",
					ExpirationDate:  &future,
					OrganizationRef: resourcemanagerv1alpha1.OrganizationReference{Name: "testorg"},
				},
			},
			existing: []client.Object{
				&iamv1alpha1.UserInvitation{
					ObjectMeta: metav1.ObjectMeta{Name: "existing-invitation"},
					Spec: iamv1alpha1.UserInvitationSpec{
						Email:           "duplicate@example.com",
						State:           "Pending",
						ExpirationDate:  &future,
						OrganizationRef: resourcemanagerv1alpha1.OrganizationReference{Name: "testorg"},
					},
				},
			},
			expectError:    true,
			errorSubstring: "organizationRef",
		},
		"success when duplicate invitation has expired": {
			invitation: &iamv1alpha1.UserInvitation{
				ObjectMeta: metav1.ObjectMeta{Name: "duplicate-invitation"},
				Spec: iamv1alpha1.UserInvitationSpec{
					Email:           "duplicate@example.com",
					State:           "Pending",
					ExpirationDate:  &future,
					OrganizationRef: resourcemanagerv1alpha1.OrganizationReference{Name: "testorg"},
				},
			},
			existing: []client.Object{
				&iamv1alpha1.UserInvitation{
					ObjectMeta: metav1.ObjectMeta{Name: "existing-invitation"},
					Spec: iamv1alpha1.UserInvitationSpec{
						Email:           "duplicate@example.com",
						State:           "Pending",
						ExpirationDate:  &past,
						OrganizationRef: resourcemanagerv1alpha1.OrganizationReference{Name: "testorg"},
					},
				},
			},
			expectError: false,
		},
		"success when duplicate invitation has been declined": {
			invitation: &iamv1alpha1.UserInvitation{
				ObjectMeta: metav1.ObjectMeta{Name: "duplicate-invitation"},
				Spec: iamv1alpha1.UserInvitationSpec{
					Email:           "duplicate@example.com",
					State:           "Pending",
					OrganizationRef: resourcemanagerv1alpha1.OrganizationReference{Name: "testorg"},
				},
			},
			existing: []client.Object{
				&iamv1alpha1.UserInvitation{
					ObjectMeta: metav1.ObjectMeta{Name: "existing-invitation"},
					Spec: iamv1alpha1.UserInvitationSpec{
						Email:           "duplicate@example.com",
						State:           "Declined",
						OrganizationRef: resourcemanagerv1alpha1.OrganizationReference{Name: "testorg"},
					},
				},
			},
			expectError: false,
		},
		"success when duplicate invitation was accepted but never granted membership": {
			invitation: &iamv1alpha1.UserInvitation{
				ObjectMeta: metav1.ObjectMeta{Name: "duplicate-invitation"},
				Spec: iamv1alpha1.UserInvitationSpec{
					Email:           "duplicate@example.com",
					State:           "Pending",
					OrganizationRef: resourcemanagerv1alpha1.OrganizationReference{Name: "testorg"},
				},
			},
			existing: []client.Object{
				&iamv1alpha1.UserInvitation{
					ObjectMeta: metav1.ObjectMeta{Name: "existing-invitation"},
					Spec: iamv1alpha1.UserInvitationSpec{
						Email:           "duplicate@example.com",
						State:           "Accepted",
						ExpirationDate:  &past,
						OrganizationRef: resourcemanagerv1alpha1.OrganizationReference{Name: "testorg"},
					},
				},
			},
			expectError: false,
		},
		"error when user is already a member of organization": {
			invitation: &iamv1alpha1.UserInvitation{
				ObjectMeta: metav1.ObjectMeta{Name: "already-member"},
				Spec: iamv1alpha1.UserInvitationSpec{
					Email:           "member@example.com",
					State:           "Pending",
					OrganizationRef: resourcemanagerv1alpha1.OrganizationReference{Name: "testorg"},
				},
			},
			existing: []client.Object{
				// Existing user with same email
				&iamv1alpha1.User{
					ObjectMeta: metav1.ObjectMeta{Name: "existing-user"},
					Spec:       iamv1alpha1.UserSpec{Email: "member@example.com"},
				},
				// Membership linking user to organization
				&resourcemanagerv1alpha1.OrganizationMembership{
					ObjectMeta: metav1.ObjectMeta{Name: "membership"},
					Spec: resourcemanagerv1alpha1.OrganizationMembershipSpec{
						OrganizationRef: resourcemanagerv1alpha1.OrganizationReference{Name: "testorg"},
						UserRef:         resourcemanagerv1alpha1.MemberReference{Name: "existing-user"},
					},
				},
			},
			expectError:    true,
			errorSubstring: "already a member of the organization",
		},
		"success when user is not a member of the organization": {
			invitation: &iamv1alpha1.UserInvitation{
				ObjectMeta: metav1.ObjectMeta{Name: "not-a-member"},
				Spec: iamv1alpha1.UserInvitationSpec{
					Email:           "member@example.com",
					State:           "Pending",
					OrganizationRef: resourcemanagerv1alpha1.OrganizationReference{Name: "testorg"},
				},
			},
			existing: []client.Object{
				// Existing user with same email
				&iamv1alpha1.User{
					ObjectMeta: metav1.ObjectMeta{Name: "existing-user"},
					Spec:       iamv1alpha1.UserSpec{Email: "member@example.com"},
				},
				// Membership linking user to organization
				&resourcemanagerv1alpha1.OrganizationMembership{
					ObjectMeta: metav1.ObjectMeta{Name: "membership"},
					Spec: resourcemanagerv1alpha1.OrganizationMembershipSpec{
						OrganizationRef: resourcemanagerv1alpha1.OrganizationReference{Name: "testorg"},
						UserRef:         resourcemanagerv1alpha1.MemberReference{Name: "existing-user-2"},
					},
				},
			},
			expectError: false,
		},
		"success when user does not exist": {
			invitation: &iamv1alpha1.UserInvitation{
				ObjectMeta: metav1.ObjectMeta{Name: "not-a-member"},
				Spec: iamv1alpha1.UserInvitationSpec{
					Email:           "member@example.com",
					State:           "Pending",
					OrganizationRef: resourcemanagerv1alpha1.OrganizationReference{Name: "testorg"},
				},
			},
			existing:    []client.Object{},
			expectError: false,
		},
	}

	// Common admission request used across sub-tests
	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Namespace: "organization-testorg",
			UserInfo:  authenticationv1.UserInfo{Username: "tester"},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			// Build fake client with any existing objects for this test case
			builder := fake.NewClientBuilder().WithScheme(runtimeScheme)
			if len(tc.existing) > 0 {
				builder = builder.WithObjects(tc.existing...)
			}
			// Add composite key index to mimic real indexer behaviour
			builder = builder.WithIndex(&iamv1alpha1.UserInvitation{}, userInvitationCompositeKey, func(raw client.Object) []string {
				ui := raw.(*iamv1alpha1.UserInvitation)
				return []string{buildUserInvitationCompositeKey(*ui)}
			})
			builder = builder.WithIndex(&iamv1alpha1.User{}, userEmailKey, func(raw client.Object) []string {
				user := raw.(*iamv1alpha1.User)
				return []string{strings.ToLower(user.Spec.Email)}
			})
			builder = builder.WithIndex(&resourcemanagerv1alpha1.OrganizationMembership{}, organizationMembershipCompositeKey, func(raw client.Object) []string {
				om := raw.(*resourcemanagerv1alpha1.OrganizationMembership)
				return []string{buildOrganizationMembershipCompositeKey(om.Spec.OrganizationRef.Name, om.Spec.UserRef.Name)}
			})

			fakeClient := builder.Build()

			validator := &UserInvitationValidator{client: fakeClient}

			ctx := admission.NewContextWithRequest(context.Background(), req)

			warnings, err := validator.ValidateCreate(ctx, tc.invitation)
			if tc.expectError {
				assert.Error(t, err)
				if tc.errorSubstring != "" {
					assert.Contains(t, err.Error(), tc.errorSubstring)
				}
			} else {
				assert.NoError(t, err)
			}
			assert.Empty(t, warnings)
		})
	}
}

// TestUserInvitationValidator_ValidateUpdate verifies that accepting an invitation
// whose expiration date has passed is rejected so the invitee is told the link is
// no longer valid, while all other updates (including unrelated metadata-only
// updates on an expired invitation) remain allowed.
func TestUserInvitationValidator_ValidateUpdate(t *testing.T) {
	now := time.Now().UTC()
	past := metav1.NewTime(now.Add(-1 * time.Hour))
	future := metav1.NewTime(now.Add(1 * time.Hour))

	tests := map[string]struct {
		oldInvitation  *iamv1alpha1.UserInvitation
		newInvitation  *iamv1alpha1.UserInvitation
		expectError    bool
		errorSubstring string
	}{
		"reject accepting an expired invitation": {
			oldInvitation: &iamv1alpha1.UserInvitation{
				ObjectMeta: metav1.ObjectMeta{Name: "inv"},
				Spec: iamv1alpha1.UserInvitationSpec{
					Email:           "test@example.com",
					State:           "Pending",
					ExpirationDate:  &past,
					OrganizationRef: resourcemanagerv1alpha1.OrganizationReference{Name: "testorg"},
				},
			},
			newInvitation: &iamv1alpha1.UserInvitation{
				ObjectMeta: metav1.ObjectMeta{Name: "inv"},
				Spec: iamv1alpha1.UserInvitationSpec{
					Email:           "test@example.com",
					State:           "Accepted",
					ExpirationDate:  &past,
					OrganizationRef: resourcemanagerv1alpha1.OrganizationReference{Name: "testorg"},
				},
			},
			expectError:    true,
			errorSubstring: "the invitation has expired and can no longer be accepted; ask the inviter to send a new invitation",
		},
		"allow accepting a live invitation with a future expiration": {
			oldInvitation: &iamv1alpha1.UserInvitation{
				ObjectMeta: metav1.ObjectMeta{Name: "inv"},
				Spec: iamv1alpha1.UserInvitationSpec{
					Email:           "test@example.com",
					State:           "Pending",
					ExpirationDate:  &future,
					OrganizationRef: resourcemanagerv1alpha1.OrganizationReference{Name: "testorg"},
				},
			},
			newInvitation: &iamv1alpha1.UserInvitation{
				ObjectMeta: metav1.ObjectMeta{Name: "inv"},
				Spec: iamv1alpha1.UserInvitationSpec{
					Email:           "test@example.com",
					State:           "Accepted",
					ExpirationDate:  &future,
					OrganizationRef: resourcemanagerv1alpha1.OrganizationReference{Name: "testorg"},
				},
			},
			expectError: false,
		},
		"allow accepting an invitation with no expiration date": {
			oldInvitation: &iamv1alpha1.UserInvitation{
				ObjectMeta: metav1.ObjectMeta{Name: "inv"},
				Spec: iamv1alpha1.UserInvitationSpec{
					Email:           "test@example.com",
					State:           "Pending",
					OrganizationRef: resourcemanagerv1alpha1.OrganizationReference{Name: "testorg"},
				},
			},
			newInvitation: &iamv1alpha1.UserInvitation{
				ObjectMeta: metav1.ObjectMeta{Name: "inv"},
				Spec: iamv1alpha1.UserInvitationSpec{
					Email:           "test@example.com",
					State:           "Accepted",
					OrganizationRef: resourcemanagerv1alpha1.OrganizationReference{Name: "testorg"},
				},
			},
			expectError: false,
		},
		"allow unrelated metadata-only update on an expired invitation": {
			oldInvitation: &iamv1alpha1.UserInvitation{
				ObjectMeta: metav1.ObjectMeta{Name: "inv"},
				Spec: iamv1alpha1.UserInvitationSpec{
					Email:           "test@example.com",
					State:           "Pending",
					ExpirationDate:  &past,
					OrganizationRef: resourcemanagerv1alpha1.OrganizationReference{Name: "testorg"},
				},
			},
			newInvitation: &iamv1alpha1.UserInvitation{
				ObjectMeta: metav1.ObjectMeta{Name: "inv", Labels: map[string]string{"note": "updated"}},
				Spec: iamv1alpha1.UserInvitationSpec{
					Email:           "test@example.com",
					State:           "Pending",
					ExpirationDate:  &past,
					OrganizationRef: resourcemanagerv1alpha1.OrganizationReference{Name: "testorg"},
				},
			},
			expectError: false,
		},
		"allow declining an expired invitation": {
			oldInvitation: &iamv1alpha1.UserInvitation{
				ObjectMeta: metav1.ObjectMeta{Name: "inv"},
				Spec: iamv1alpha1.UserInvitationSpec{
					Email:           "test@example.com",
					State:           "Pending",
					ExpirationDate:  &past,
					OrganizationRef: resourcemanagerv1alpha1.OrganizationReference{Name: "testorg"},
				},
			},
			newInvitation: &iamv1alpha1.UserInvitation{
				ObjectMeta: metav1.ObjectMeta{Name: "inv"},
				Spec: iamv1alpha1.UserInvitationSpec{
					Email:           "test@example.com",
					State:           "Declined",
					ExpirationDate:  &past,
					OrganizationRef: resourcemanagerv1alpha1.OrganizationReference{Name: "testorg"},
				},
			},
			expectError: false,
		},
		"allow an expired Accepted invitation to be updated (controller finalizer/metadata pass)": {
			oldInvitation: &iamv1alpha1.UserInvitation{
				ObjectMeta: metav1.ObjectMeta{Name: "inv"},
				Spec: iamv1alpha1.UserInvitationSpec{
					Email:           "test@example.com",
					State:           "Accepted",
					ExpirationDate:  &past,
					OrganizationRef: resourcemanagerv1alpha1.OrganizationReference{Name: "testorg"},
				},
			},
			newInvitation: &iamv1alpha1.UserInvitation{
				ObjectMeta: metav1.ObjectMeta{Name: "inv", Finalizers: []string{"iam.miloapis.com/userinvitation"}},
				Spec: iamv1alpha1.UserInvitationSpec{
					Email:           "test@example.com",
					State:           "Accepted",
					ExpirationDate:  &past,
					OrganizationRef: resourcemanagerv1alpha1.OrganizationReference{Name: "testorg"},
				},
			},
			expectError: false,
		},
	}

	validator := &UserInvitationValidator{client: inviteeClient("test@example.com")}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			ctx := admission.NewContextWithRequest(context.Background(), admission.Request{
				AdmissionRequest: admissionv1.AdmissionRequest{
					Namespace: "organization-testorg",
					UserInfo:  authenticationv1.UserInfo{Username: "tester", UID: inviteeUserName},
				},
			})

			warnings, err := validator.ValidateUpdate(ctx, tc.oldInvitation, tc.newInvitation)
			if tc.expectError {
				assert.Error(t, err)
				// The rejection must surface as an API-fatal Invalid error (the
				// same shape ValidateCreate uses), not a plain error, so callers
				// see an admission denial rather than a transient failure.
				assert.True(t, kerrors.IsInvalid(err), "expected an Invalid API error, got: %v", err)
				if tc.errorSubstring != "" {
					assert.Contains(t, err.Error(), tc.errorSubstring)
				}
			} else {
				assert.NoError(t, err)
			}
			assert.Empty(t, warnings)
		})
	}
}

func TestUserInvitationValidator_ValidateUpdate_ExpirationDate(t *testing.T) {
	now := time.Now().UTC()
	withinLimit := metav1.NewTime(now.Add(24 * time.Hour))
	beyondLimit := metav1.NewTime(now.Add(userInvitationMaxLifetime + time.Hour))
	legacy := metav1.NewTime(now.Add(365 * 24 * time.Hour))

	invitation := func(expiry *metav1.Time) *iamv1alpha1.UserInvitation {
		return &iamv1alpha1.UserInvitation{
			ObjectMeta: metav1.ObjectMeta{Name: "inv"},
			Spec: iamv1alpha1.UserInvitationSpec{
				Email:           "test@example.com",
				State:           iamv1alpha1.UserInvitationStatePending,
				ExpirationDate:  expiry,
				OrganizationRef: resourcemanagerv1alpha1.OrganizationReference{Name: "testorg"},
			},
		}
	}

	tests := map[string]struct {
		oldExpiry      *metav1.Time
		newExpiry      *metav1.Time
		errorSubstring string
	}{
		"allow an update that leaves no expiration date":             {},
		"allow an update that keeps an expiration date beyond limit": {oldExpiry: &legacy, newExpiry: &legacy},
		"allow setting an expiration date within the limit":          {newExpiry: &withinLimit},
		"reject setting an expiration date beyond the limit": {
			newExpiry:      &beyondLimit,
			errorSubstring: "expirationDate must be within 30 days from now",
		},
		"reject removing an expiration date": {
			oldExpiry:      &withinLimit,
			errorSubstring: "expirationDate cannot be removed",
		},
	}

	validator := &UserInvitationValidator{client: inviteeClient("test@example.com")}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			ctx := admission.NewContextWithRequest(context.Background(), admission.Request{
				AdmissionRequest: admissionv1.AdmissionRequest{
					Namespace: "organization-testorg",
					UserInfo:  authenticationv1.UserInfo{Username: "tester", UID: inviteeUserName},
				},
			})

			_, err := validator.ValidateUpdate(ctx, invitation(tc.oldExpiry), invitation(tc.newExpiry))
			if tc.errorSubstring == "" {
				assert.NoError(t, err)
				return
			}
			assert.True(t, kerrors.IsInvalid(err), "expected an Invalid API error, got: %v", err)
			assert.Contains(t, err.Error(), tc.errorSubstring)
		})
	}
}

const inviteeUserName = "invitee"

func inviteeClient(email string, extra ...client.Object) client.Client {
	scheme := runtime.NewScheme()
	_ = iamv1alpha1.AddToScheme(scheme)
	objs := append([]client.Object{&iamv1alpha1.User{
		ObjectMeta: metav1.ObjectMeta{Name: inviteeUserName},
		Spec:       iamv1alpha1.UserSpec{Email: email},
	}}, extra...)
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
}

func TestUserInvitationValidator_ValidateUpdate_StateChangeRequiresInvitee(t *testing.T) {
	pending := &iamv1alpha1.UserInvitation{
		ObjectMeta: metav1.ObjectMeta{Name: "inv", Namespace: "organization-testorg"},
		Spec: iamv1alpha1.UserInvitationSpec{
			Email:           "Invitee@Example.com",
			State:           iamv1alpha1.UserInvitationStatePending,
			OrganizationRef: resourcemanagerv1alpha1.OrganizationReference{Name: "testorg"},
		},
	}
	withState := func(state iamv1alpha1.UserInvitationStateType) *iamv1alpha1.UserInvitation {
		ui := pending.DeepCopy()
		ui.Spec.State = state
		return ui
	}
	otherUser := &iamv1alpha1.User{
		ObjectMeta: metav1.ObjectMeta{Name: "org-admin"},
		Spec:       iamv1alpha1.UserSpec{Email: "admin@example.com"},
	}
	validator := &UserInvitationValidator{client: inviteeClient("invitee@example.com", otherUser)}

	const refusal = "only the invited user can accept or decline this invitation"

	for name, tc := range map[string]struct {
		newObj    *iamv1alpha1.UserInvitation
		userInfo  authenticationv1.UserInfo
		wantError bool
	}{
		"invitee accepts":                       {newObj: withState(iamv1alpha1.UserInvitationStateAccepted), userInfo: authenticationv1.UserInfo{UID: inviteeUserName}},
		"invitee declines":                      {newObj: withState(iamv1alpha1.UserInvitationStateDeclined), userInfo: authenticationv1.UserInfo{UID: inviteeUserName}},
		"platform accepts":                      {newObj: withState(iamv1alpha1.UserInvitationStateAccepted), userInfo: authenticationv1.UserInfo{UID: "admin", Groups: []string{systemMastersGroup}}},
		"another registered user accepts":       {newObj: withState(iamv1alpha1.UserInvitationStateAccepted), userInfo: authenticationv1.UserInfo{UID: otherUser.Name}, wantError: true},
		"another registered user declines":      {newObj: withState(iamv1alpha1.UserInvitationStateDeclined), userInfo: authenticationv1.UserInfo{UID: otherUser.Name}, wantError: true},
		"requester with no User accepts":        {newObj: withState(iamv1alpha1.UserInvitationStateAccepted), userInfo: authenticationv1.UserInfo{UID: "ghost"}, wantError: true},
		"requester with no uid accepts":         {newObj: withState(iamv1alpha1.UserInvitationStateAccepted), wantError: true},
		"another user edits without state move": {newObj: pending.DeepCopy(), userInfo: authenticationv1.UserInfo{UID: otherUser.Name}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := admission.NewContextWithRequest(context.Background(), admission.Request{
				AdmissionRequest: admissionv1.AdmissionRequest{Namespace: "organization-testorg", UserInfo: tc.userInfo},
			})
			_, err := validator.ValidateUpdate(ctx, pending, tc.newObj)
			if !tc.wantError {
				assert.NoError(t, err)
				return
			}
			assert.Error(t, err)
			assert.True(t, kerrors.IsInvalid(err), "expected an Invalid API error, got: %v", err)
			assert.Contains(t, err.Error(), refusal)
		})
	}
}

func TestUserInvitationValidator_ValidateCreate_StateMustBePending(t *testing.T) {
	tests := map[string]struct {
		state       iamv1alpha1.UserInvitationStateType
		groups      []string
		expectError bool
	}{
		"pending":                  {state: iamv1alpha1.UserInvitationStatePending},
		"accepted":                 {state: iamv1alpha1.UserInvitationStateAccepted, expectError: true},
		"declined":                 {state: iamv1alpha1.UserInvitationStateDeclined, expectError: true},
		"empty":                    {state: "", expectError: true},
		"accepted by the platform": {state: iamv1alpha1.UserInvitationStateAccepted, groups: []string{systemMastersGroup}},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			fakeClient := fake.NewClientBuilder().WithScheme(runtimeScheme).
				WithIndex(&iamv1alpha1.UserInvitation{}, userInvitationCompositeKey, func(raw client.Object) []string {
					return []string{buildUserInvitationCompositeKey(*raw.(*iamv1alpha1.UserInvitation))}
				}).
				WithIndex(&iamv1alpha1.User{}, userEmailKey, func(raw client.Object) []string {
					return []string{strings.ToLower(raw.(*iamv1alpha1.User).Spec.Email)}
				}).
				WithIndex(&resourcemanagerv1alpha1.OrganizationMembership{}, organizationMembershipCompositeKey, func(raw client.Object) []string {
					om := raw.(*resourcemanagerv1alpha1.OrganizationMembership)
					return []string{buildOrganizationMembershipCompositeKey(om.Spec.OrganizationRef.Name, om.Spec.UserRef.Name)}
				}).Build()
			validator := &UserInvitationValidator{client: fakeClient}
			req := admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
				Namespace: "organization-testorg",
				UserInfo:  authenticationv1.UserInfo{Username: "tester", Groups: tc.groups},
			}}
			ctx := admission.NewContextWithRequest(context.Background(), req)
			_, err := validator.ValidateCreate(ctx, &iamv1alpha1.UserInvitation{
				ObjectMeta: metav1.ObjectMeta{Name: "inv"},
				Spec: iamv1alpha1.UserInvitationSpec{
					Email:           "someone@example.com",
					State:           tc.state,
					OrganizationRef: resourcemanagerv1alpha1.OrganizationReference{Name: "testorg"},
				},
			})
			if tc.expectError {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), "a new invitation must be Pending")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestUserInvitationValidator_ValidateCreate_OrgContextAssignableRoles(t *testing.T) {
	const assignableNS = "datum-cloud"
	const systemNS = "milo-system"
	const orgNS = "organization-testorg"

	datumRole := &iamv1alpha1.Role{ObjectMeta: metav1.ObjectMeta{Name: "org-viewer", Namespace: assignableNS}}
	systemRole := &iamv1alpha1.Role{ObjectMeta: metav1.ObjectMeta{Name: "internal-admin", Namespace: systemNS}}
	orgRole := &iamv1alpha1.Role{ObjectMeta: metav1.ObjectMeta{Name: "local-role", Namespace: orgNS}}

	fakeClient := fake.NewClientBuilder().WithScheme(runtimeScheme).
		WithObjects(datumRole, systemRole, orgRole).
		WithIndex(&iamv1alpha1.UserInvitation{}, userInvitationCompositeKey, func(raw client.Object) []string {
			return []string{buildUserInvitationCompositeKey(*raw.(*iamv1alpha1.UserInvitation))}
		}).
		WithIndex(&iamv1alpha1.User{}, userEmailKey, func(raw client.Object) []string {
			return []string{strings.ToLower(raw.(*iamv1alpha1.User).Spec.Email)}
		}).
		WithIndex(&resourcemanagerv1alpha1.OrganizationMembership{}, organizationMembershipCompositeKey, func(raw client.Object) []string {
			om := raw.(*resourcemanagerv1alpha1.OrganizationMembership)
			return []string{buildOrganizationMembershipCompositeKey(om.Spec.OrganizationRef.Name, om.Spec.UserRef.Name)}
		}).Build()

	validator := &UserInvitationValidator{
		client:                   fakeClient,
		systemNamespace:          systemNS,
		assignableRolesNamespace: assignableNS,
	}

	orgReq := admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		Namespace: orgNS,
		UserInfo: authenticationv1.UserInfo{
			Username: "org-admin",
			Extra: map[string]authenticationv1.ExtraValue{
				iamv1alpha1.ParentNameExtraKey:     {"testorg"},
				iamv1alpha1.ParentKindExtraKey:     {"Organization"},
				iamv1alpha1.ParentAPIGroupExtraKey: {resourcemanagerv1alpha1.GroupVersion.Group},
			},
		},
	}}
	platformReq := admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		Namespace: orgNS,
		UserInfo:  authenticationv1.UserInfo{Username: "controller"},
	}}

	inviteWithRole := func(role iamv1alpha1.RoleReference) *iamv1alpha1.UserInvitation {
		return &iamv1alpha1.UserInvitation{
			ObjectMeta: metav1.ObjectMeta{Name: "inv", Namespace: orgNS},
			Spec: iamv1alpha1.UserInvitationSpec{
				Email:           "someone@example.com",
				State:           iamv1alpha1.UserInvitationStatePending,
				OrganizationRef: resourcemanagerv1alpha1.OrganizationReference{Name: "testorg"},
				Roles:           []iamv1alpha1.RoleReference{role},
			},
		}
	}

	for name, tc := range map[string]struct {
		req         admission.Request
		role        iamv1alpha1.RoleReference
		expectError bool
		contains    string
	}{
		"org context allows datum-cloud role": {
			req:  orgReq,
			role: iamv1alpha1.RoleReference{Name: "org-viewer", Namespace: assignableNS},
		},
		"org context rejects milo-system role": {
			req:         orgReq,
			role:        iamv1alpha1.RoleReference{Name: "internal-admin", Namespace: systemNS},
			expectError: true,
			contains:    `supported values: "datum-cloud"`,
		},
		"org context rejects org-namespace role": {
			req:         orgReq,
			role:        iamv1alpha1.RoleReference{Name: "local-role", Namespace: orgNS},
			expectError: true,
			contains:    `supported values: "datum-cloud"`,
		},
		"org context rejects empty role namespace": {
			req:         orgReq,
			role:        iamv1alpha1.RoleReference{Name: "org-viewer"},
			expectError: true,
			contains:    `supported values: "datum-cloud"`,
		},
		"org context rejects missing role in datum-cloud": {
			req:         orgReq,
			role:        iamv1alpha1.RoleReference{Name: "missing", Namespace: assignableNS},
			expectError: true,
			contains:    "datum-cloud/missing",
		},
		"platform context still allows milo-system role": {
			req:  platformReq,
			role: iamv1alpha1.RoleReference{Name: "internal-admin", Namespace: systemNS},
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := admission.NewContextWithRequest(context.Background(), tc.req)
			_, err := validator.ValidateCreate(ctx, inviteWithRole(tc.role))
			if tc.expectError {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), tc.contains)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}
