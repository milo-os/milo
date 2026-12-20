package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// WorkloadIdentityNetworkRule lets tokens from one of the project's registered issuers, whose claims match its
// conditions, join one of the project's networks. Registering an issuer admits no one: a network admits a workload
// only through a rule that names it. A controller checks each rule and publishes the result in status; consumers
// use only Ready rules, together with the state of the issuer and network they name.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:metadata:annotations="discovery.miloapis.com/parent-contexts=Project"
// +kubebuilder:printcolumn:name="Issuer",type="string",JSONPath=".spec.issuerRef.name"
// +kubebuilder:printcolumn:name="Network",type="string",JSONPath=".spec.networkRef.name"
// +kubebuilder:printcolumn:name="Disabled",type="boolean",JSONPath=".spec.disabled"
// +kubebuilder:printcolumn:name="Ready",type="string",JSONPath=".status.conditions[?(@.type=='Ready')].status"
// +kubebuilder:printcolumn:name="Reason",type="string",JSONPath=".status.conditions[?(@.type=='Ready')].reason",priority=1
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
type WorkloadIdentityNetworkRule struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   WorkloadIdentityNetworkRuleSpec   `json:"spec"`
	Status WorkloadIdentityNetworkRuleStatus `json:"status,omitempty"`
}

// WorkloadIdentityNetworkRuleSpec says which tokens may join which network.
type WorkloadIdentityNetworkRuleSpec struct {
	// IssuerRef names a WorkloadIdentityIssuer in the same project. Only that issuer's tokens can match. It
	// cannot change, so a rule's trust never moves to another issuer: to trust another, write another rule.
	// +required
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="issuerRef cannot be changed"
	IssuerRef WorkloadIdentityObjectReference `json:"issuerRef"`

	// Subject holds the conditions a token's claims must meet. They may change; how soon a change reaches
	// sessions already admitted depends on delivery to the network's gateways.
	// +required
	Subject WorkloadIdentitySubject `json:"subject"`

	// NetworkRef names the network in the same project that matching tokens may join. It cannot change: to name
	// another network, write another rule.
	// +required
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="networkRef cannot be changed"
	NetworkRef WorkloadIdentityNetworkReference `json:"networkRef"`

	// Disabled stops consumers from using this rule.
	// +optional
	Disabled bool `json:"disabled,omitempty"`
}

// WorkloadIdentityNetworkReference names a network in the rule's own project.
type WorkloadIdentityNetworkReference struct {
	// APIGroup is the network kind's API group.
	// +optional
	// +kubebuilder:default=networking.datumapis.com
	// +kubebuilder:validation:Enum=networking.datumapis.com
	APIGroup string `json:"apiGroup,omitempty"`

	// Kind is the network's kind.
	// +optional
	// +kubebuilder:default=Network
	// +kubebuilder:validation:Enum=Network
	Kind string `json:"kind,omitempty"`

	// Namespace is the network's namespace in the project.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Namespace string `json:"namespace"`

	// Name is the network's name.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
}

// WorkloadIdentityNetworkRuleStatus is what consumers read.
type WorkloadIdentityNetworkRuleStatus struct {
	// Issuer is the exact iss value of the issuer the rule names, copied from its status.
	// +optional
	Issuer string `json:"issuer,omitempty"`

	// IssuerUID is the uid of the issuer the rule names, recorded the first time the controller judges the enabled
	// rule with that issuer present and not being deleted, accepted or not, and never changed. An issuer recreated
	// under the same name has another uid, and the rule no longer applies to it.
	// +optional
	IssuerUID string `json:"issuerUID,omitempty"`

	// NetworkUID is the uid of the network the rule names, recorded and kept as IssuerUID is.
	// +optional
	NetworkUID string `json:"networkUID,omitempty"`

	// IssuerObservedGeneration is the issuer's status.observedGeneration when the rule was last accepted: the
	// version of the issuer's verified settings the rule was judged with. A consumer uses the rule only with an
	// issuer status at this generation or later, so a rule is never combined with issuer settings older than those
	// it was accepted with. Kept as it is while the rule isn't Ready.
	// +optional
	IssuerObservedGeneration int64 `json:"issuerObservedGeneration,omitempty"`

	// ObservedGeneration is the spec generation this status describes.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions: Ready and Disabled.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// WorkloadIdentityNetworkRule condition types and reasons, which consumers read from status.
const (
	// WorkloadIdentityNetworkRuleReadyCondition is true when consumers may use the rule.
	WorkloadIdentityNetworkRuleReadyCondition = "Ready"
	// WorkloadIdentityNetworkRuleDisabledCondition is true when spec.disabled is set.
	WorkloadIdentityNetworkRuleDisabledCondition = "Disabled"

	// WorkloadIdentityNetworkRuleAcceptedReason sets Ready=True: the issuer and the network exist and are the
	// ones the rule was accepted for, the issuer is Ready, and the rule's conditions are ones the network's
	// gateways enforce.
	WorkloadIdentityNetworkRuleAcceptedReason = "Accepted"
	// WorkloadIdentityNetworkRuleDisabledReason: spec.disabled is set.
	WorkloadIdentityNetworkRuleDisabledReason = "Disabled"
	// WorkloadIdentityNetworkRuleIssuerNotFoundReason: no issuer of that name in the project, or it is being
	// deleted.
	WorkloadIdentityNetworkRuleIssuerNotFoundReason = "IssuerNotFound"
	// WorkloadIdentityNetworkRuleNetworkNotFoundReason: no network of that namespace and name in the project, or it
	// is being deleted.
	WorkloadIdentityNetworkRuleNetworkNotFoundReason = "NetworkNotFound"
	// WorkloadIdentityNetworkRuleReferenceReplacedReason: the issuer or the network was recreated under the same
	// name after the rule first saw it. Write a new rule to trust the new one.
	WorkloadIdentityNetworkRuleReferenceReplacedReason = "ReferenceReplaced"
	// WorkloadIdentityNetworkRuleIssuerNotReadyReason: the issuer exists but consumers may not use it: it isn't
	// Ready, it's disabled, its status is behind its spec (for a new or edited rule) or older than the one the rule
	// was accepted with, or another issuer in the project has its address.
	WorkloadIdentityNetworkRuleIssuerNotReadyReason = "IssuerNotReady"
	// WorkloadIdentityNetworkRuleSharedIssuerNeedsPinReason: the issuer signs for many customers, and no In
	// condition pins the customer's immutable ID.
	WorkloadIdentityNetworkRuleSharedIssuerNeedsPinReason = "SharedIssuerNeedsPin"
	// WorkloadIdentityNetworkRuleAwaitsClaimRulesReason: the network's gateways can't enforce the rule's conditions
	// yet: a condition goes beyond one exact value of a top-level claim. Rewrite the conditions, or wait for the
	// gateways to read claim rules.
	WorkloadIdentityNetworkRuleAwaitsClaimRulesReason = "AwaitsClaimRules"
	// WorkloadIdentityNetworkRuleConflictsWithIssuerClaimsReason: a condition names a claim the issuer itself
	// requires, with another value. Neither value overrides the other.
	WorkloadIdentityNetworkRuleConflictsWithIssuerClaimsReason = "ConflictsWithIssuerClaims"
	// WorkloadIdentityNetworkRuleTooManyClaimsReason: the issuer's own required claims and the rule's conditions
	// together name more than 16 claims.
	WorkloadIdentityNetworkRuleTooManyClaimsReason = "TooManyClaims"
	// WorkloadIdentityNetworkRuleIssuerJoinedByAnotherRuleReason: another rule, in use or older, already joins the
	// same issuer address to the same network, and the network's gateways enforce one rule per issuer until they
	// read claim rules. Inspect the other rule first: removing or disabling it lets the next waiting rule in, which
	// may not be this one.
	WorkloadIdentityNetworkRuleIssuerJoinedByAnotherRuleReason = "IssuerJoinedByAnotherRule"
	// WorkloadIdentityNetworkRuleLimitExceededReason: the network already has the most rules it may use.
	WorkloadIdentityNetworkRuleLimitExceededReason = "LimitExceeded"
)

// +kubebuilder:object:root=true

// WorkloadIdentityNetworkRuleList contains a list of WorkloadIdentityNetworkRule.
type WorkloadIdentityNetworkRuleList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []WorkloadIdentityNetworkRule `json:"items"`
}
