package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Condition and reason constants for EmailTemplate
const (
	// EmailTemplateReadyCondition is set to True when the template has been processed.
	EmailTemplateReadyCondition = "Ready"
	// EmailTemplateReadyReason is the typical reason used when reconciliation succeeds.
	EmailTemplateReadyReason = "Reconciled"
)

// EmailTemplateVariableType defines the set of supported variable kinds.
// +kubebuilder:validation:Enum=string;url
// +kubebuilder:default=string
type EmailTemplateVariableType string

const (
	EmailTemplateVariableTypeString EmailTemplateVariableType = "string"
	EmailTemplateVariableTypeURL    EmailTemplateVariableType = "url"
)

// TemplateVariable declares a variable that can be referenced in the template body or subject.
// Each variable must be listed here so that callers know which parameters are expected.
// +kubebuilder:validation:Required
// +kubebuilder:validation:Type=object
type TemplateVariable struct {
	// Name is the identifier of the variable as it appears inside the Go template (e.g. {{.UserName}}).
	// +kubebuilder:validation:Required
	Name string `json:"name"`

	// Required indicates whether the variable must be provided when rendering the template.
	// +kubebuilder:validation:Required
	Required bool `json:"required"`

	// Type provides a hint about the expected value of this variable (e.g. plain string or URL).
	// +kubebuilder:validation:Required
	Type EmailTemplateVariableType `json:"type"`
}

// EmailTemplateProvider names an email delivery provider that can host and render templates.
// +kubebuilder:validation:Enum=Resend
type EmailTemplateProvider string

const (
	// EmailTemplateProviderResend refers to a template hosted in Resend.
	EmailTemplateProviderResend EmailTemplateProvider = "Resend"
)

// EmailTemplateProviderTemplateRef points at a template hosted by an email delivery provider.
type EmailTemplateProviderTemplateRef struct {
	// Provider names the email delivery provider that hosts the template.
	// +kubebuilder:validation:Required
	Provider EmailTemplateProvider `json:"provider"`

	// ID is the provider's identifier for the template: a template ID or an alias.
	// The provider resolves it at send time, so Milo does not check that it exists.
	//
	// For Resend, prefer an alias such as "user-welcome" over a generated template ID.
	// Each environment uses its own Resend account, so an alias keeps the manifest
	// the same across environments.
	//
	// The provider owns rendering in this mode and matches an Email's variables to the
	// provider-side template by name, so the names in spec.variables must match the
	// variable names declared on the provider-side template exactly.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	ID string `json:"id"`
}

// EmailTemplateSpec defines the desired state of EmailTemplate.
//
// A template works in one of two modes:
//
//   - Inline mode (providerTemplateRef unset): subject, htmlBody, and textBody hold Go
//     templates that the email provider renders. All three are required.
//   - Provider template mode (providerTemplateRef set): the email provider renders a
//     template it hosts. subject, htmlBody, and textBody are optional and serve as the
//     inline copy, for example to roll back. A body that is set must still be a valid Go
//     template that uses the declared variables.
//
// +kubebuilder:validation:XValidation:rule="has(self.providerTemplateRef) || has(self.subject)",message="subject is required unless providerTemplateRef is set"
// +kubebuilder:validation:XValidation:rule="has(self.providerTemplateRef) || has(self.htmlBody)",message="htmlBody is required unless providerTemplateRef is set"
// +kubebuilder:validation:XValidation:rule="has(self.providerTemplateRef) || has(self.textBody)",message="textBody is required unless providerTemplateRef is set"
type EmailTemplateSpec struct {
	// Subject is the string that composes the email subject line.
	// Required unless providerTemplateRef is set.
	// +kubebuilder:validation:Optional
	Subject string `json:"subject"`

	// HTMLBody is the string for the HTML representation of the message.
	// Required unless providerTemplateRef is set.
	// +kubebuilder:validation:Optional
	HTMLBody string `json:"htmlBody,omitempty"`

	// TextBody is the Go template string for the plain-text representation of the message.
	// Required unless providerTemplateRef is set.
	// +kubebuilder:validation:Optional
	TextBody string `json:"textBody,omitempty"`

	// ProviderTemplateRef points at a template hosted by the email delivery provider.
	// When set, the provider renders that template instead of subject, htmlBody, and textBody.
	// +kubebuilder:validation:Optional
	ProviderTemplateRef *EmailTemplateProviderTemplateRef `json:"providerTemplateRef,omitempty"`

	// Variables enumerates all variables that can be referenced inside the template expressions.
	// Variables are the contract for every Email that uses this template, in either mode:
	// Milo rejects an Email that omits a required variable, passes an undeclared one,
	// or passes a value that does not match the declared type.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxItems=100
	Variables []TemplateVariable `json:"variables,omitempty"`
}

// EmailTemplateStatus captures the observed state of an EmailTemplate.
// Right now we only expose standard Kubernetes conditions so callers can
// determine whether the template is ready for use.
type EmailTemplateStatus struct {
	// Conditions represent the latest available observations of an object's current state.
	// +kubebuilder:default={{type: "Ready", status: "Unknown", reason: "Unknown", message: "Waiting for control plane to reconcile", lastTransitionTime: "1970-01-01T00:00:00Z"}}
	// +kubebuilder:validation:Optional
	// +patchMergeKey=type
	// +patchStrategy=merge
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status

// EmailTemplate is the Schema for the email templates API.
// It represents a reusable e-mail template that can be rendered by substituting
// the declared variables.
// +kubebuilder:printcolumn:name="Subject",type="string",JSONPath=".spec.subject"
// +kubebuilder:printcolumn:name="Provider Template",type="string",JSONPath=".spec.providerTemplateRef.id",priority=1
// +kubebuilder:printcolumn:name="Ready",type="string",JSONPath=".status.conditions[?(@.type=='Ready')].status"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:metadata:annotations="discovery.miloapis.com/parent-contexts=Platform"
type EmailTemplate struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   EmailTemplateSpec   `json:"spec,omitempty"`
	Status EmailTemplateStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// EmailTemplateList contains a list of EmailTemplate.
type EmailTemplateList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []EmailTemplate `json:"items"`
}
