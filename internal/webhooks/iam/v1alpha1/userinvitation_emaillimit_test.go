package v1alpha1

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"go.miloapis.com/milo/internal/emaildomain"
	iamv1alpha1 "go.miloapis.com/milo/pkg/apis/iam/v1alpha1"
	notificationv1alpha1 "go.miloapis.com/milo/pkg/apis/notification/v1alpha1"
	resourcemanagerv1alpha1 "go.miloapis.com/milo/pkg/apis/resourcemanager/v1alpha1"
)

const (
	limitTestNamespace = "organization-testorg"
	limitTestTemplate  = "invitation-template"
)

var limitTestNow = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

func sentInvitationEmailObject(uid, namespace, template, address string, age time.Duration) *notificationv1alpha1.Email {
	return &notificationv1alpha1.Email{
		ObjectMeta: metav1.ObjectMeta{
			Name:              uid + userInvitationEmailNameSuffix,
			Namespace:         namespace,
			CreationTimestamp: metav1.NewTime(limitTestNow.Add(-age)),
		},
		Spec: notificationv1alpha1.EmailSpec{
			TemplateRef: notificationv1alpha1.TemplateReference{Name: template},
			Recipient:   notificationv1alpha1.EmailRecipient{EmailAddress: address},
		},
	}
}

func liveInvitationObject(uid, address string, age time.Duration, labels map[string]string) *iamv1alpha1.UserInvitation {
	return &iamv1alpha1.UserInvitation{
		ObjectMeta: metav1.ObjectMeta{
			Name:              uid,
			Namespace:         limitTestNamespace,
			UID:               types.UID(uid),
			Labels:            labels,
			CreationTimestamp: metav1.NewTime(limitTestNow.Add(-age)),
		},
		Spec: iamv1alpha1.UserInvitationSpec{
			Email:           address,
			State:           iamv1alpha1.UserInvitationStatePending,
			OrganizationRef: resourcemanagerv1alpha1.OrganizationReference{Name: "testorg"},
		},
	}
}

func newInvitation(address string) *iamv1alpha1.UserInvitation {
	return &iamv1alpha1.UserInvitation{
		ObjectMeta: metav1.ObjectMeta{Name: "new-invitation", Namespace: limitTestNamespace},
		Spec: iamv1alpha1.UserInvitationSpec{
			Email:           address,
			State:           iamv1alpha1.UserInvitationStatePending,
			OrganizationRef: resourcemanagerv1alpha1.OrganizationReference{Name: "testorg"},
		},
	}
}

func TestInvitationEmailLimiter_Check(t *testing.T) {
	defaultLimits := UserInvitationEmailLimits{
		TemplateName:       limitTestTemplate,
		RecipientInterval:  5 * time.Minute,
		OrganizationLimit:  3,
		OrganizationWindow: time.Hour,
	}
	offerLabels := map[string]string{emaildomain.JoinMethodLabel: emaildomain.JoinMethodEmailDomain}

	tests := map[string]struct {
		limits         *UserInvitationEmailLimits
		existing       []client.Object
		address        string
		wantRefused    bool
		errorSubstring string
	}{
		"allows the first invitation": {
			address: "jane@example.com",
		},
		"refuses a second email to the same address within the interval": {
			existing: []client.Object{
				sentInvitationEmailObject("a", limitTestNamespace, limitTestTemplate, "jane@example.com", 2*time.Minute),
			},
			address:        "jane@example.com",
			wantRefused:    true,
			errorSubstring: "invite this address again after 2026-12-10T12:03:01Z",
		},
		"matches the address without regard to case or spacing": {
			existing: []client.Object{
				sentInvitationEmailObject("a", limitTestNamespace, limitTestTemplate, " Jane@Example.com", 2*time.Minute),
			},
			address:     "jane@example.COM",
			wantRefused: true,
		},
		"allows the same address once the interval has passed": {
			existing: []client.Object{
				sentInvitationEmailObject("a", limitTestNamespace, limitTestTemplate, "jane@example.com", 6*time.Minute),
			},
			address: "jane@example.com",
		},
		"ignores emails sent from other templates": {
			existing: []client.Object{
				sentInvitationEmailObject("a", limitTestNamespace, "other-template", "jane@example.com", time.Minute),
			},
			address: "jane@example.com",
		},
		"ignores emails sent by other organizations": {
			existing: []client.Object{
				sentInvitationEmailObject("a", "organization-other", limitTestTemplate, "jane@example.com", time.Minute),
			},
			address: "jane@example.com",
		},
		"counts an invitation whose email is not yet sent": {
			existing: []client.Object{
				liveInvitationObject("a", "jane@example.com", time.Minute, nil),
			},
			address:     "jane@example.com",
			wantRefused: true,
		},
		"ignores email domain offers, which send no email": {
			existing: []client.Object{
				liveInvitationObject("a", "jane@example.com", time.Minute, offerLabels),
			},
			address: "jane@example.com",
		},
		"refuses when deleted invitations already used the organization limit": {
			existing: []client.Object{
				sentInvitationEmailObject("a", limitTestNamespace, limitTestTemplate, "a@example.com", 50*time.Minute),
				sentInvitationEmailObject("b", limitTestNamespace, limitTestTemplate, "b@example.com", 30*time.Minute),
				sentInvitationEmailObject("c", limitTestNamespace, limitTestTemplate, "c@example.com", 10*time.Minute),
			},
			address:        "jane@example.com",
			wantRefused:    true,
			errorSubstring: "limit of 3 invitation emails per 1h; you can send another invitation after 2026-12-10T12:10:01Z",
		},
		"drops emails older than the organization window": {
			existing: []client.Object{
				sentInvitationEmailObject("a", limitTestNamespace, limitTestTemplate, "a@example.com", 61*time.Minute),
				sentInvitationEmailObject("b", limitTestNamespace, limitTestTemplate, "b@example.com", 30*time.Minute),
				sentInvitationEmailObject("c", limitTestNamespace, limitTestTemplate, "c@example.com", 10*time.Minute),
			},
			address: "jane@example.com",
		},
		"counts an invitation and its email once": {
			existing: []client.Object{
				liveInvitationObject("a", "a@example.com", 20*time.Minute, nil),
				sentInvitationEmailObject("a", limitTestNamespace, limitTestTemplate, "a@example.com", 20*time.Minute),
				sentInvitationEmailObject("b", limitTestNamespace, limitTestTemplate, "b@example.com", 10*time.Minute),
			},
			address: "jane@example.com",
		},
		"counts invitations without an email toward the organization limit": {
			existing: []client.Object{
				liveInvitationObject("a", "a@example.com", time.Minute, nil),
				liveInvitationObject("b", "b@example.com", time.Minute, nil),
				sentInvitationEmailObject("c", limitTestNamespace, limitTestTemplate, "c@example.com", 10*time.Minute),
			},
			address:     "jane@example.com",
			wantRefused: true,
		},
		"allows everything when the limits are disabled": {
			limits: &UserInvitationEmailLimits{TemplateName: limitTestTemplate},
			existing: []client.Object{
				sentInvitationEmailObject("a", limitTestNamespace, limitTestTemplate, "jane@example.com", time.Minute),
				sentInvitationEmailObject("b", limitTestNamespace, limitTestTemplate, "b@example.com", time.Minute),
				sentInvitationEmailObject("c", limitTestNamespace, limitTestTemplate, "c@example.com", time.Minute),
			},
			address: "jane@example.com",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			limits := defaultLimits
			if tc.limits != nil {
				limits = *tc.limits
			}
			limiter := invitationEmailLimiter{
				reader: fake.NewClientBuilder().WithScheme(runtimeScheme).WithObjects(tc.existing...).Build(),
				limits: limits,
				now:    func() time.Time { return limitTestNow },
			}

			err := limiter.check(context.Background(), limitTestNamespace, newInvitation(tc.address))
			if !tc.wantRefused {
				assert.NoError(t, err)
				return
			}
			assert.True(t, kerrors.IsTooManyRequests(err), "want 429, got %v", err)
			if tc.errorSubstring != "" {
				assert.Contains(t, err.Error(), tc.errorSubstring)
			}
		})
	}
}

func TestUserInvitationValidator_ValidateCreate_EmailLimits(t *testing.T) {
	tests := map[string]struct {
		groups      []string
		wantRefused bool
	}{
		"refuses an organization member over the limit": {
			groups:      []string{"system:authenticated"},
			wantRefused: true,
		},
		"exempts the platform": {
			groups: []string{systemMastersGroup},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			c := fake.NewClientBuilder().WithScheme(runtimeScheme).
				WithObjects(sentInvitationEmailObject("a", limitTestNamespace, limitTestTemplate, "jane@example.com", time.Minute)).
				WithIndex(&iamv1alpha1.UserInvitation{}, userInvitationCompositeKey, func(raw client.Object) []string {
					return []string{buildUserInvitationCompositeKey(*raw.(*iamv1alpha1.UserInvitation))}
				}).
				WithIndex(&iamv1alpha1.User{}, userEmailKey, func(raw client.Object) []string {
					return []string{strings.ToLower(raw.(*iamv1alpha1.User).Spec.Email)}
				}).
				Build()
			validator := &UserInvitationValidator{
				client: c,
				emailLimits: invitationEmailLimiter{
					reader: c,
					limits: UserInvitationEmailLimits{TemplateName: limitTestTemplate, RecipientInterval: 5 * time.Minute},
					now:    func() time.Time { return limitTestNow },
				},
			}
			ctx := admission.NewContextWithRequest(context.Background(), admission.Request{
				AdmissionRequest: admissionv1.AdmissionRequest{
					Namespace: limitTestNamespace,
					UserInfo:  authenticationv1.UserInfo{Username: "requester", Groups: tc.groups},
				},
			})

			_, err := validator.ValidateCreate(ctx, newInvitation("jane@example.com"))
			if tc.wantRefused {
				assert.True(t, kerrors.IsTooManyRequests(err), "want 429, got %v", err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}
