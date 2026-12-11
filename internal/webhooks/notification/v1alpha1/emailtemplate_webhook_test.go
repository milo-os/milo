package v1alpha1

import (
	"context"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	notificationv1alpha1 "go.miloapis.com/milo/pkg/apis/notification/v1alpha1"
)

func TestEmailTemplateValidator_ValidateCreate(t *testing.T) {
	validator := &EmailTemplateValidator{}

	tests := []struct {
		name      string
		htmlBody  string
		textBody  string
		variables []notificationv1alpha1.TemplateVariable
		wantValid bool
		wantErrs  int // expected number of field errors when invalid
	}{
		{
			name:     "valid template",
			htmlBody: `<p>Hello {{.UserName}}</p>`,
			textBody: `Hello {{.UserName}}`,
			variables: []notificationv1alpha1.TemplateVariable{{
				Name:     "UserName",
				Required: true,
				Type:     notificationv1alpha1.EmailTemplateVariableTypeString,
			}},
			wantValid: true,
		},
		{
			name:     "html parse error",
			htmlBody: `<p>Hello {{.UserName}</p>`, // missing closing }}
			textBody: `Hello {{.UserName}}`,
			variables: []notificationv1alpha1.TemplateVariable{{
				Name:     "UserName",
				Required: true,
				Type:     notificationv1alpha1.EmailTemplateVariableTypeString,
			}},
			wantValid: false,
			wantErrs:  1,
		},
		{
			name:      "undeclared variable in html",
			htmlBody:  `<p>Hello {{.UserName}}</p>`,
			textBody:  `Hi there`,
			variables: nil,
			wantValid: false,
			wantErrs:  1,
		},
		{
			name:     "required variable not used",
			htmlBody: `<p>Hello world</p>`,
			textBody: `Hi there`,
			variables: []notificationv1alpha1.TemplateVariable{{
				Name:     "UserName",
				Required: true,
				Type:     notificationv1alpha1.EmailTemplateVariableTypeString,
			}},
			wantValid: false,
			wantErrs:  2, // one for each body
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpl := buildEmailTemplate(tt.htmlBody, tt.textBody, tt.variables)
			_, err := validator.ValidateCreate(context.Background(), tmpl)
			if tt.wantValid {
				if err != nil {
					t.Fatalf("expected no error, got %v", err)
				}
			} else {
				if err == nil {
					t.Fatalf("expected validation error, got nil")
				}
				if !apierrors.IsInvalid(err) {
					t.Fatalf("expected invalid error, got %v", err)
				}
				statusErr := err.(*apierrors.StatusError)
				if len(statusErr.ErrStatus.Details.Causes) != tt.wantErrs {
					t.Fatalf("expected %d causes, got %d: %v", tt.wantErrs, len(statusErr.ErrStatus.Details.Causes), statusErr.ErrStatus.Details.Causes)
				}
			}
		})
	}
}

func buildEmailTemplate(html, text string, vars []notificationv1alpha1.TemplateVariable) *notificationv1alpha1.EmailTemplate {
	return &notificationv1alpha1.EmailTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name: "sample",
		},
		Spec: notificationv1alpha1.EmailTemplateSpec{
			Subject:   "Subject",
			HTMLBody:  html,
			TextBody:  text,
			Variables: vars,
		},
	}
}

func TestEmailTemplateValidator_ProviderTemplateMode(t *testing.T) {
	validator := &EmailTemplateValidator{}
	userName := []notificationv1alpha1.TemplateVariable{{
		Name:     "UserName",
		Required: true,
		Type:     notificationv1alpha1.EmailTemplateVariableTypeString,
	}}
	resendRef := &notificationv1alpha1.EmailTemplateProviderTemplateRef{
		Provider: notificationv1alpha1.EmailTemplateProviderResend,
		ID:       "user-welcome",
	}

	tests := []struct {
		name        string
		spec        notificationv1alpha1.EmailTemplateSpec
		wantValid   bool
		wantCauses  []string // expected cause fields, in any order
		wantMessage string   // substring expected in the error message
	}{
		{
			name:      "provider template without inline fields",
			spec:      notificationv1alpha1.EmailTemplateSpec{ProviderTemplateRef: resendRef, Variables: userName},
			wantValid: true,
		},
		{
			name: "provider template with valid inline fields",
			spec: notificationv1alpha1.EmailTemplateSpec{
				ProviderTemplateRef: resendRef,
				Subject:             "Welcome",
				HTMLBody:            `<p>Hello {{.UserName}}</p>`,
				TextBody:            `Hello {{.UserName}}`,
				Variables:           userName,
			},
			wantValid: true,
		},
		{
			name: "provider template with only an html body",
			spec: notificationv1alpha1.EmailTemplateSpec{
				ProviderTemplateRef: resendRef,
				HTMLBody:            `<p>Hello {{.UserName}}</p>`,
				Variables:           userName,
			},
			wantValid: true,
		},
		{
			name: "provider template with an html body that does not parse",
			spec: notificationv1alpha1.EmailTemplateSpec{
				ProviderTemplateRef: resendRef,
				HTMLBody:            `<p>Hello {{.UserName}</p>`,
				Variables:           userName,
			},
			wantCauses:  []string{"spec.htmlBody"},
			wantMessage: "not a valid Go template",
		},
		{
			name: "provider template with a text body that misses a required variable",
			spec: notificationv1alpha1.EmailTemplateSpec{
				ProviderTemplateRef: resendRef,
				TextBody:            `Hello`,
				Variables:           userName,
			},
			wantCauses:  []string{"spec.textBody"},
			wantMessage: `required variable "UserName" is not referenced in textBody`,
		},
		{
			name: "inline mode still checks an empty html body",
			spec: notificationv1alpha1.EmailTemplateSpec{
				Subject:   "Welcome",
				TextBody:  `Hello {{.UserName}}`,
				Variables: userName,
			},
			wantCauses:  []string{"spec.htmlBody"},
			wantMessage: `required variable "UserName" is not referenced in htmlBody`,
		},
		{
			name:      "inline mode with no required variables accepts empty fields",
			spec:      notificationv1alpha1.EmailTemplateSpec{},
			wantValid: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpl := &notificationv1alpha1.EmailTemplate{ObjectMeta: metav1.ObjectMeta{Name: "sample"}, Spec: tt.spec}
			_, err := validator.ValidateCreate(context.Background(), tmpl)
			if tt.wantValid {
				if err != nil {
					t.Fatalf("expected no error, got %v", err)
				}
				return
			}
			if !apierrors.IsInvalid(err) {
				t.Fatalf("expected invalid error, got %v", err)
			}
			if !strings.Contains(err.Error(), tt.wantMessage) {
				t.Fatalf("error %q does not contain %q", err.Error(), tt.wantMessage)
			}
			var got []string
			for _, cause := range err.(*apierrors.StatusError).ErrStatus.Details.Causes {
				got = append(got, cause.Field)
			}
			if !sameElements(got, tt.wantCauses) {
				t.Fatalf("expected causes on %v, got %v", tt.wantCauses, got)
			}
		})
	}
}

func sameElements(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	counts := make(map[string]int, len(a))
	for _, s := range a {
		counts[s]++
	}
	for _, s := range b {
		counts[s]--
		if counts[s] < 0 {
			return false
		}
	}
	return true
}
