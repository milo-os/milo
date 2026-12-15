package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// DocumentRevisionReadyCondition reports whether the revision's content
	// hash has been computed.
	DocumentRevisionReadyCondition = "Ready"
)

// DocumentVersion is a semantic version with a leading v, for example v2.0.0.
// +kubebuilder:validation:Pattern=`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`
// +kubebuilder:validation:MaxLength=32
type DocumentVersion string

// ContentFormat is the markup a revision's content is written in.
// +kubebuilder:validation:Enum=Markdown;HTML
type ContentFormat string

const (
	// ContentFormatMarkdown is Markdown content.
	ContentFormatMarkdown ContentFormat = "Markdown"
	// ContentFormatHTML is HTML content.
	ContentFormatHTML ContentFormat = "HTML"
)

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status

// DocumentRevision freezes one version of a Document's text. Its spec can't
// change after creation, and it can't be deleted: acceptances point to it as
// the text the user saw. To replace a mistaken revision, publish a higher
// version whose effectiveDate is no later than the mistaken one's.
//
// A revision whose spec.restricted is true is hidden from every caller that
// isn't allowed get on the documentrevisions/hidden subresource.
// The name must be the document name, a dash, and the version with its dots
// replaced by dashes, for example terms-of-service-v2-0-0, so the API server
// stores at most one revision per document and version.
// +kubebuilder:validation:XValidation:rule="self.metadata.name == self.spec.documentRef.name + '-' + self.spec.version.replace('.', '-')",message="metadata.name must be <spec.documentRef.name>-<spec.version with dots replaced by dashes>, for example terms-of-service-v2-0-0"
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="Document",type="string",JSONPath=".spec.documentRef.name"
// +kubebuilder:printcolumn:name="Version",type="string",JSONPath=".spec.version"
// +kubebuilder:printcolumn:name="Effective",type="date",JSONPath=".spec.effectiveDate"
// +kubebuilder:printcolumn:name="Ready",type="string",JSONPath=".status.conditions[?(@.type=='Ready')].status"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
// +kubebuilder:selectablefield:JSONPath=".spec.documentRef.name"
// +kubebuilder:selectablefield:JSONPath=".spec.version"
// +kubebuilder:selectablefield:JSONPath=".spec.restricted"
// +kubebuilder:metadata:annotations="iam.miloapis.com/hidden-field=spec.restricted"
// +kubebuilder:metadata:annotations="discovery.miloapis.com/parent-contexts=Platform,Organization,User"
type DocumentRevision struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   DocumentRevisionSpec   `json:"spec,omitempty"`
	Status DocumentRevisionStatus `json:"status,omitempty"`
}

// DocumentRevisionSpec defines one version of a document's text, and who may
// accept it on whose behalf.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec is immutable"
type DocumentRevisionSpec struct {
	// DocumentRef names the Document this revision belongs to.
	// +kubebuilder:validation:Required
	DocumentRef DocumentReference `json:"documentRef"`

	// Version is this revision's semantic version. It must be higher than the
	// version of every earlier revision of the same document.
	// +kubebuilder:validation:Required
	Version DocumentVersion `json:"version"`

	// EffectiveDate is when the revision takes effect. Users may accept it
	// from the moment it is created.
	// +kubebuilder:validation:Required
	EffectiveDate metav1.Time `json:"effectiveDate"`

	// ChangesSummary tells users what changed since the previous revision.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxLength=2000
	ChangesSummary string `json:"changesSummary,omitempty"`

	// Content is the revision's text.
	// +kubebuilder:validation:Required
	Content DocumentRevisionContent `json:"content"`

	// ExpectedSubjectKinds lists the kinds an acceptance may be on behalf of.
	// It also decides whose TermsAccepted condition the document counts
	// toward: a document that requires acceptance counts for a User or an
	// Organization only when its current revision lists that subject's kind.
	// For example, Terms that bind the customer list Organization, and a
	// Privacy Policy each person accepts lists User.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=2
	// +listType=map
	// +listMapKey=apiGroup
	// +listMapKey=kind
	ExpectedSubjectKinds []SubjectKind `json:"expectedSubjectKinds"`

	// ExpectedAccepterKinds lists the kinds that may accept the revision.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=1
	// +listType=map
	// +listMapKey=apiGroup
	// +listMapKey=kind
	ExpectedAccepterKinds []AccepterKind `json:"expectedAccepterKinds"`

	// Restricted hides the revision from callers that aren't allowed get on
	// the documentrevisions/hidden subresource. The server copies it from the
	// Document at creation. Clients should leave it unset.
	// +kubebuilder:validation:Optional
	Restricted bool `json:"restricted,omitempty"`
}

// DocumentRevisionContent holds a revision's text.
type DocumentRevisionContent struct {
	// Format is the markup the text is written in.
	// +kubebuilder:validation:Required
	Format ContentFormat `json:"format"`

	// Data is the text, exactly as users see it. The content hash covers
	// these bytes with no normalization.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=262144
	Data string `json:"data"`
}

// SubjectKind is a kind an acceptance may be on behalf of.
// +kubebuilder:validation:XValidation:rule="(self.apiGroup == 'iam.miloapis.com' && self.kind == 'User') || (self.apiGroup == 'resourcemanager.miloapis.com' && self.kind == 'Organization')",message="subject kind must be iam.miloapis.com/User or resourcemanager.miloapis.com/Organization"
type SubjectKind struct {
	// APIGroup is the kind's API group.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Enum=iam.miloapis.com;resourcemanager.miloapis.com
	APIGroup string `json:"apiGroup"`

	// Kind is the kind's name.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Enum=User;Organization
	Kind string `json:"kind"`
}

// AccepterKind is a kind that may accept a revision.
type AccepterKind struct {
	// APIGroup is the kind's API group.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Enum=iam.miloapis.com
	APIGroup string `json:"apiGroup"`

	// Kind is the kind's name.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Enum=User
	Kind string `json:"kind"`
}

// DocumentRevisionStatus defines the observed state of DocumentRevision.
type DocumentRevisionStatus struct {
	// ContentHash is SHA-256 over spec.content.data, written as
	// sha256:<hex>.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:Pattern=`^sha256:[0-9a-f]{64}$`
	ContentHash string `json:"contentHash,omitempty"`

	// Conditions represent the latest available observations of the
	// revision's state.
	// +kubebuilder:validation:Optional
	// +listType=map
	// +listMapKey=type
	// +patchMergeKey=type
	// +patchStrategy=merge
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`
}

// +kubebuilder:object:root=true

// DocumentRevisionList contains a list of DocumentRevision.
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
type DocumentRevisionList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DocumentRevision `json:"items"`
}
