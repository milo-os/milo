package v1alpha1

// The subject schema of WorkloadIdentityNetworkRule: which of an issuer's tokens a rule selects, by conditions on
// their claims. It has a file of its own so that the conditions are defined once.

// WorkloadIdentityObjectReference names an object in the rule's own project.
type WorkloadIdentityObjectReference struct {
	// Name is the object's name.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
}

// WorkloadIdentitySubject holds a rule's conditions on a token's claims. A token matches when every
// condition does.
type WorkloadIdentitySubject struct {
	// Claims are the conditions, all of which must match. Conditions narrow which of the issuer's tokens
	// match; they don't by themselves confine a rule to one customer, since a condition can match every token
	// its issuer signs. For an issuer the catalog lists as signing for many customers, the controller requires
	// an In condition on the customer's own immutable ID.
	// +required
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	Claims []ClaimCondition `json:"claims"`
}

// ClaimCondition is one condition on a token's claim.
//
// +kubebuilder:validation:XValidation:rule="self.operator == 'In' ? (has(self.values) && size(self.values) >= 1) : (!has(self.values) || size(self.values) == 0)",message="In needs 1 to 32 values, and Exists takes none"
type ClaimCondition struct {
	// Path names the claim by JSON Pointer (RFC 6901), such as /repository_id, or /kubernetes.io/namespace
	// for a nested claim. In a name, "~1" stands for "/" and "~0" for "~". The claims iss, aud, exp, nbf,
	// iat and jti, and anything inside them, are checked by the issuer reference and token verification,
	// and cannot be named here.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	// +kubebuilder:validation:Pattern=`^(/([^~/]|~[01])*)+$`
	// +kubebuilder:validation:XValidation:rule="!self.matches('^/(iss|aud|exp|nbf|iat|jti)(/|$)')",message="iss, aud, exp, nbf, iat and jti are checked by other fields and cannot be named here"
	Path string `json:"path"`

	// Operator is In, for a string claim equal to one of the values, or an array claim with such a string
	// element; or Exists, for a claim present and not null. A missing claim never matches, and values are
	// compared as written: a number or a boolean never matches In.
	// +required
	Operator ClaimOperator `json:"operator"`

	// Values are the strings In compares with, each up to 256 characters. In needs 1 to 32; Exists takes none.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MaxLength=256
	Values []string `json:"values,omitempty"`
}

// ClaimOperator is a claim condition's test.
// +kubebuilder:validation:Enum=In;Exists
type ClaimOperator string

const (
	// ClaimOperatorIn matches a string claim equal to one of the values, or an array with one.
	ClaimOperatorIn ClaimOperator = "In"
	// ClaimOperatorExists matches a claim that is present and not null.
	ClaimOperatorExists ClaimOperator = "Exists"
)
