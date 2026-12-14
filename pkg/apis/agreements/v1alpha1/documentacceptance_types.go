package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// AcceptanceMethod is how a user reached the acceptance.
// +kubebuilder:validation:Enum=Web;CLI;API
type AcceptanceMethod string

const (
	// AcceptanceMethodWeb is an acceptance made in a web portal.
	AcceptanceMethodWeb AcceptanceMethod = "Web"
	// AcceptanceMethodCLI is an acceptance made in a command-line tool.
	AcceptanceMethodCLI AcceptanceMethod = "CLI"
	// AcceptanceMethodAPI is an acceptance made directly through the API.
	AcceptanceMethodAPI AcceptanceMethod = "API"
)

// SignatureType is the form the user's agreement took.
// +kubebuilder:validation:Enum=Checkbox
type SignatureType string

const (
	// SignatureTypeCheckbox is agreement given by ticking a box or clicking a
	// button.
	SignatureTypeCheckbox SignatureType = "Checkbox"
)

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true

// DocumentAcceptance records one user accepting one DocumentRevision, on
// their own behalf or for an organization. It can't be changed or deleted
// after creation.
//
// In the user and organization contexts, callers see and create only
// acceptances whose spec.accepterRef.name is their own user ID.
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="Revision",type="string",JSONPath=".spec.documentRevisionRef.name"
// +kubebuilder:printcolumn:name="Subject Kind",type="string",JSONPath=".spec.subjectRef.kind"
// +kubebuilder:printcolumn:name="Subject",type="string",JSONPath=".spec.subjectRef.name"
// +kubebuilder:printcolumn:name="Accepter",type="string",JSONPath=".spec.accepterRef.name"
// +kubebuilder:printcolumn:name="Accepted",type="date",JSONPath=".spec.acceptedAt"
// +kubebuilder:selectablefield:JSONPath=".spec.documentRevisionRef.name"
// +kubebuilder:selectablefield:JSONPath=".spec.subjectRef.kind"
// +kubebuilder:selectablefield:JSONPath=".spec.subjectRef.name"
// +kubebuilder:selectablefield:JSONPath=".spec.accepterRef.name"
// +kubebuilder:metadata:annotations="iam.miloapis.com/owner-field=spec.accepterRef.name"
// +kubebuilder:metadata:annotations="discovery.miloapis.com/parent-contexts=Platform,Organization,User"
type DocumentAcceptance struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec DocumentAcceptanceSpec `json:"spec,omitempty"`
}

// DocumentAcceptanceSpec is the frozen record of an acceptance.
//
// accepterRef, acceptedAt, and documentRevisionRef.contentHash are optional
// in requests because the server fills them in, but every stored acceptance
// has them.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec is immutable"
// +kubebuilder:validation:XValidation:rule="has(self.accepterRef)",message="accepterRef is required"
// +kubebuilder:validation:XValidation:rule="has(self.acceptedAt)",message="acceptedAt is required"
// +kubebuilder:validation:XValidation:rule="has(self.documentRevisionRef.contentHash)",message="documentRevisionRef.contentHash is required"
// +kubebuilder:validation:XValidation:rule="!has(self.accepterRef) || self.subjectRef.kind != 'User' || self.subjectRef.name == self.accepterRef.name",message="a user can accept only on their own behalf: when subjectRef is a User, it must name the accepter"
type DocumentAcceptanceSpec struct {
	// DocumentRevisionRef identifies the revision accepted, down to the hash
	// of its text.
	// +kubebuilder:validation:Required
	DocumentRevisionRef DocumentRevisionReference `json:"documentRevisionRef"`

	// SubjectRef is the user or organization the acceptance is on behalf of.
	// In the user and organization contexts, only a user who holds the
	// organization's owner role may accept on an organization's behalf. A
	// platform-context caller may name any existing user as the accepter.
	// +kubebuilder:validation:Required
	SubjectRef SubjectReference `json:"subjectRef"`

	// AccepterRef is the user who accepted. The server fills it in from the
	// request when it is omitted.
	// +kubebuilder:validation:Optional
	AccepterRef *AccepterReference `json:"accepterRef,omitempty"`

	// AcceptedAt is when the server recorded the acceptance. The server
	// always sets it and overwrites any value the client sends.
	// +kubebuilder:validation:Optional
	AcceptedAt *metav1.Time `json:"acceptedAt,omitempty"`

	// Context describes how the acceptance was made. The values are reported
	// by the caller.
	// +kubebuilder:validation:Required
	Context AcceptanceContext `json:"context"`

	// Signature is the form the user's agreement took.
	// +kubebuilder:validation:Required
	Signature AcceptanceSignature `json:"signature"`
}

// DocumentRevisionReference identifies an accepted revision.
type DocumentRevisionReference struct {
	// Name is the name of the DocumentRevision.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`

	// Version is the revision's version, which must match the revision.
	// +kubebuilder:validation:Required
	Version DocumentVersion `json:"version"`

	// ContentHash is SHA-256 of the text the user saw, written as
	// sha256:<hex>. It must match the revision's content. The server fills
	// it in when it is omitted.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:Pattern=`^sha256:[0-9a-f]{64}$`
	ContentHash string `json:"contentHash,omitempty"`
}

// SubjectReference points to the user or organization an acceptance is on
// behalf of.
// +kubebuilder:validation:XValidation:rule="(self.apiGroup == 'iam.miloapis.com' && self.kind == 'User') || (self.apiGroup == 'resourcemanager.miloapis.com' && self.kind == 'Organization')",message="subject must be an iam.miloapis.com/User or a resourcemanager.miloapis.com/Organization"
type SubjectReference struct {
	// APIGroup is the subject's API group.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Enum=iam.miloapis.com;resourcemanager.miloapis.com
	APIGroup string `json:"apiGroup"`

	// Kind is the subject's kind.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Enum=User;Organization
	Kind string `json:"kind"`

	// Name is the subject's name.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
}

// AccepterReference points to the user who accepted.
type AccepterReference struct {
	// APIGroup is the accepter's API group.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Enum=iam.miloapis.com
	APIGroup string `json:"apiGroup"`

	// Kind is the accepter's kind.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Enum=User
	Kind string `json:"kind"`

	// Name is the accepter's user ID.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
}

// AcceptanceContext describes how an acceptance was made, as reported by the
// caller. The API server never sees the end user's network address, so treat
// these values as only as trustworthy as the client that sent them.
type AcceptanceContext struct {
	// Method is how the user reached the acceptance.
	// +kubebuilder:validation:Required
	Method AcceptanceMethod `json:"method"`

	// IPAddress is the end user's IP address as the client saw it.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxLength=45
	// +kubebuilder:validation:XValidation:rule="isIP(self)",message="ipAddress must be an IPv4 or IPv6 address"
	IPAddress string `json:"ipAddress,omitempty"`

	// UserAgent is the end user's user agent as the client saw it.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxLength=1024
	UserAgent string `json:"userAgent,omitempty"`

	// Language is the language the document was shown in, as a BCP 47 tag
	// such as en-US.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxLength=35
	Language string `json:"language,omitempty"`
}

// AcceptanceSignature is the form a user's agreement took.
type AcceptanceSignature struct {
	// Type is the kind of signature.
	// +kubebuilder:validation:Required
	Type SignatureType `json:"type"`
}

// +kubebuilder:object:root=true

// DocumentAcceptanceList contains a list of DocumentAcceptance.
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
type DocumentAcceptanceList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DocumentAcceptance `json:"items"`
}
