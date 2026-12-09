package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// DocumentReadyCondition reports whether the Document has a revision in
	// effect.
	DocumentReadyCondition = "Ready"
)

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status

// Document names an agreement, such as the Terms of Service or the Privacy
// Policy. Its text lives in DocumentRevisions; the Document points to the
// revision currently in effect.
//
// A Document whose spec.restricted is true is hidden from every caller that
// isn't allowed get on the documents/hidden subresource.
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="Title",type="string",JSONPath=".spec.title"
// +kubebuilder:printcolumn:name="Type",type="string",JSONPath=".spec.documentType"
// +kubebuilder:printcolumn:name="Requires Acceptance",type="boolean",JSONPath=".spec.requiresAcceptance"
// +kubebuilder:printcolumn:name="Latest Version",type="string",JSONPath=".status.latestRevisionRef.version"
// +kubebuilder:printcolumn:name="Ready",type="string",JSONPath=".status.conditions[?(@.type=='Ready')].status"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
// +kubebuilder:selectablefield:JSONPath=".spec.documentType"
// +kubebuilder:selectablefield:JSONPath=".spec.restricted"
// +kubebuilder:metadata:annotations="iam.miloapis.com/hidden-field=spec.restricted"
// +kubebuilder:metadata:annotations="discovery.miloapis.com/parent-contexts=Platform,Organization,User"
type Document struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   DocumentSpec   `json:"spec,omitempty"`
	Status DocumentStatus `json:"status,omitempty"`
}

// DocumentSpec defines the desired state of Document. Only title and
// description can change after creation.
// +kubebuilder:validation:XValidation:rule="self.documentType == oldSelf.documentType",message="documentType is immutable"
// +kubebuilder:validation:XValidation:rule="has(self.category) == has(oldSelf.category) && (!has(self.category) || self.category == oldSelf.category)",message="category is immutable"
// +kubebuilder:validation:XValidation:rule="has(self.jurisdiction) == has(oldSelf.jurisdiction) && (!has(self.jurisdiction) || self.jurisdiction == oldSelf.jurisdiction)",message="jurisdiction is immutable"
// +kubebuilder:validation:XValidation:rule="(has(self.requiresAcceptance) && self.requiresAcceptance) == (has(oldSelf.requiresAcceptance) && oldSelf.requiresAcceptance)",message="requiresAcceptance is immutable"
// +kubebuilder:validation:XValidation:rule="has(self.appliesTo) == has(oldSelf.appliesTo) && (!has(self.appliesTo) || self.appliesTo == oldSelf.appliesTo)",message="appliesTo is immutable"
// +kubebuilder:validation:XValidation:rule="has(self.supersedes) == has(oldSelf.supersedes) && (!has(self.supersedes) || self.supersedes == oldSelf.supersedes)",message="supersedes is immutable"
// +kubebuilder:validation:XValidation:rule="(has(self.restricted) && self.restricted) == (has(self.appliesTo) && has(self.appliesTo.organizations) && size(self.appliesTo.organizations) > 0)",message="restricted must be true exactly when appliesTo.organizations is set"
type DocumentSpec struct {
	// Title is the human-readable name of the document.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=200
	Title string `json:"title"`

	// Description says briefly what the document covers.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxLength=1000
	Description string `json:"description,omitempty"`

	// DocumentType groups documents of the same kind, for example
	// TermsOfService or PrivacyPolicy. It is free-form PascalCase.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[A-Z][A-Za-z0-9]*$`
	DocumentType string `json:"documentType"`

	// Category is a free-form grouping, for example Legal.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxLength=63
	Category string `json:"category,omitempty"`

	// Jurisdiction is the legal jurisdiction the document is written for,
	// for example US.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxLength=63
	Jurisdiction string `json:"jurisdiction,omitempty"`

	// RequiresAcceptance makes the document count toward the TermsAccepted
	// condition of the users and organizations it applies to, limited to the
	// subject kinds its current revision lists in expectedSubjectKinds.
	// +kubebuilder:validation:Optional
	RequiresAcceptance bool `json:"requiresAcceptance,omitempty"`

	// AppliesTo limits the document to specific customers. When omitted, the
	// document applies to every customer.
	//
	// Reserved for customer-specific agreements: v1 admission refuses a
	// non-empty value.
	// +kubebuilder:validation:Optional
	AppliesTo *DocumentAppliesTo `json:"appliesTo,omitempty"`

	// Supersedes names the standard Document that this one replaces for the
	// organizations in appliesTo.
	//
	// Reserved for customer-specific agreements: v1 admission refuses a
	// value.
	// +kubebuilder:validation:Optional
	Supersedes *DocumentReference `json:"supersedes,omitempty"`

	// Restricted hides the document from callers that aren't allowed get on
	// the documents/hidden subresource. The server sets it: true exactly when
	// appliesTo lists organizations. Clients should leave it unset.
	// +kubebuilder:validation:Optional
	Restricted bool `json:"restricted,omitempty"`
}

// DocumentAppliesTo lists the customers a document applies to.
type DocumentAppliesTo struct {
	// Organizations lists the organizations the document applies to, by name.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxItems=100
	// +listType=set
	Organizations []string `json:"organizations,omitempty"`
}

// DocumentReference points to a Document.
type DocumentReference struct {
	// Name is the name of the Document.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
}

// DocumentStatus defines the observed state of Document.
type DocumentStatus struct {
	// LatestRevisionRef points to the revision currently in effect: the
	// highest version whose effectiveDate has passed.
	// +kubebuilder:validation:Optional
	LatestRevisionRef *LatestRevisionReference `json:"latestRevisionRef,omitempty"`

	// Conditions represent the latest available observations of the
	// document's state.
	// +kubebuilder:validation:Optional
	// +listType=map
	// +listMapKey=type
	// +patchMergeKey=type
	// +patchStrategy=merge
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`
}

// LatestRevisionReference points to the revision of a Document that is in
// effect.
type LatestRevisionReference struct {
	// Name is the name of the DocumentRevision.
	// +kubebuilder:validation:Required
	Name string `json:"name"`

	// Version is the revision's version.
	// +kubebuilder:validation:Required
	Version DocumentVersion `json:"version"`

	// EffectiveDate is when the revision took effect.
	// +kubebuilder:validation:Required
	EffectiveDate metav1.Time `json:"effectiveDate"`
}

// +kubebuilder:object:root=true

// DocumentList contains a list of Document.
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
type DocumentList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Document `json:"items"`
}
