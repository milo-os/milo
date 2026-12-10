package v1alpha1

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	iamv1alpha1 "go.miloapis.com/milo/pkg/apis/iam/v1alpha1"
	notificationv1alpha1 "go.miloapis.com/milo/pkg/apis/notification/v1alpha1"
)

const (
	DefaultUserInvitationEmailRecipientInterval  = 5 * time.Minute
	DefaultUserInvitationEmailOrganizationLimit  = 100
	DefaultUserInvitationEmailOrganizationWindow = time.Hour
)

const userInvitationEmailNameSuffix = "-user-invitation"

type UserInvitationEmailLimits struct {
	TemplateName       string
	RecipientInterval  time.Duration
	OrganizationLimit  int
	OrganizationWindow time.Duration
}

type invitationEmailLimiter struct {
	reader client.Reader
	limits UserInvitationEmailLimits
	now    func() time.Time
}

type sentInvitationEmail struct {
	recipient string
	sentAt    time.Time
}

func (l invitationEmailLimiter) enabled() bool {
	return l.limits.RecipientInterval > 0 || (l.limits.OrganizationLimit > 0 && l.limits.OrganizationWindow > 0)
}

func (l invitationEmailLimiter) check(ctx context.Context, namespace string, ui *iamv1alpha1.UserInvitation) error {
	if !l.enabled() {
		return nil
	}

	now := l.now()
	lookback := l.limits.RecipientInterval
	if l.limits.OrganizationLimit > 0 {
		lookback = max(lookback, l.limits.OrganizationWindow)
	}
	sent, err := l.sentSince(ctx, namespace, now.Add(-lookback))
	if err != nil {
		return err
	}

	if l.limits.RecipientInterval > 0 {
		recipient := normalizeInvitationRecipient(ui.Spec.Email)
		var last time.Time
		for _, s := range sent {
			if s.recipient == recipient && s.sentAt.After(now.Add(-l.limits.RecipientInterval)) && s.sentAt.After(last) {
				last = s.sentAt
			}
		}
		if !last.IsZero() {
			return errors.NewTooManyRequests(fmt.Sprintf(
				"an invitation email was sent to %s recently; you can invite this address again after %s",
				ui.Spec.Email, formatRetryTime(last.Add(l.limits.RecipientInterval))), 0)
		}
	}

	if l.limits.OrganizationLimit > 0 && l.limits.OrganizationWindow > 0 {
		var inWindow []time.Time
		for _, s := range sent {
			if s.sentAt.After(now.Add(-l.limits.OrganizationWindow)) {
				inWindow = append(inWindow, s.sentAt)
			}
		}
		if len(inWindow) >= l.limits.OrganizationLimit {
			slices.SortFunc(inWindow, func(a, b time.Time) int { return a.Compare(b) })
			retryAt := inWindow[len(inWindow)-l.limits.OrganizationLimit].Add(l.limits.OrganizationWindow)
			return errors.NewTooManyRequests(fmt.Sprintf(
				"this organization has reached its limit of %d invitation emails per %s; you can send another invitation after %s",
				l.limits.OrganizationLimit, formatWindow(l.limits.OrganizationWindow), formatRetryTime(retryAt)), 0)
		}
	}

	return nil
}

func (l invitationEmailLimiter) sentSince(ctx context.Context, namespace string, since time.Time) ([]sentInvitationEmail, error) {
	sent := map[string]sentInvitationEmail{}

	var emails notificationv1alpha1.EmailList
	if err := l.reader.List(ctx, &emails, client.InNamespace(namespace)); err != nil {
		userinvitationlog.Error(err, "failed to list invitation Emails", "namespace", namespace)
		return nil, errors.NewInternalError(fmt.Errorf("failed to list invitation Emails: %w", err))
	}
	for _, email := range emails.Items {
		if email.Spec.TemplateRef.Name != l.limits.TemplateName || email.CreationTimestamp.Time.Before(since) {
			continue
		}
		sent[email.Name] = sentInvitationEmail{
			recipient: normalizeInvitationRecipient(email.Spec.Recipient.EmailAddress),
			sentAt:    email.CreationTimestamp.Time,
		}
	}

	var invitations iamv1alpha1.UserInvitationList
	if err := l.reader.List(ctx, &invitations, client.InNamespace(namespace)); err != nil {
		userinvitationlog.Error(err, "failed to list UserInvitations", "namespace", namespace)
		return nil, errors.NewInternalError(fmt.Errorf("failed to list UserInvitations: %w", err))
	}
	for i := range invitations.Items {
		ui := &invitations.Items[i]
		if isEmailDomainOffer(ui) || ui.CreationTimestamp.Time.Before(since) {
			continue
		}
		name := string(ui.UID) + userInvitationEmailNameSuffix
		if _, ok := sent[name]; ok {
			continue
		}
		sent[name] = sentInvitationEmail{
			recipient: normalizeInvitationRecipient(ui.Spec.Email),
			sentAt:    ui.CreationTimestamp.Time,
		}
	}

	result := make([]sentInvitationEmail, 0, len(sent))
	for _, s := range sent {
		result = append(result, s)
	}
	return result, nil
}

func normalizeInvitationRecipient(address string) string {
	return strings.ToLower(strings.TrimSpace(address))
}

func formatRetryTime(t time.Time) string {
	return t.UTC().Truncate(time.Second).Add(time.Second).Format(time.RFC3339)
}

func formatWindow(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}
