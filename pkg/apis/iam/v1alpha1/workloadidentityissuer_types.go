package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// WorkloadIdentityIssuer registers, in one project, an issuer whose tokens workloads may present. A
// controller verifies the issuer's signing keys and publishes the usable ones in status; consumers read
// status only.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:metadata:annotations="discovery.miloapis.com/parent-contexts=Project"
// +kubebuilder:printcolumn:name="Issuer",type="string",JSONPath=".status.issuer"
// +kubebuilder:printcolumn:name="Disabled",type="boolean",JSONPath=".spec.disabled"
// +kubebuilder:printcolumn:name="Ready",type="string",JSONPath=".status.conditions[?(@.type=='Ready')].status"
// +kubebuilder:printcolumn:name="Domain Verified",type="string",JSONPath=".status.conditions[?(@.type=='DomainVerified')].status"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
type WorkloadIdentityIssuer struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   WorkloadIdentityIssuerSpec   `json:"spec"`
	Status WorkloadIdentityIssuerStatus `json:"status,omitempty"`
}

// WorkloadIdentityIssuerSpec registers an OpenID Connect issuer.
type WorkloadIdentityIssuerSpec struct {
	// OIDC is the OpenID Connect issuer and where its signing keys come from.
	// +required
	OIDC *OIDCIssuer `json:"oidc"`

	// RequiredClaims are claims a token must carry with exactly these string values.
	// +optional
	// +kubebuilder:validation:MaxProperties=16
	// +kubebuilder:validation:XValidation:rule="self.all(k, size(k) >= 1 && size(k) <= 128)",message="claim names must be 1 to 128 characters"
	// +kubebuilder:validation:XValidation:rule="self.all(k, !(k in ['iss', 'aud', 'exp', 'nbf', 'iat', 'jti']))",message="iss, aud, exp, nbf, iat and jti are checked by other fields and cannot be required here"
	RequiredClaims map[string]ClaimValue `json:"requiredClaims,omitempty"`

	// MaxTokenLifetime bounds the lifetime consumers accept for tokens from this issuer, measured as exp
	// minus iat. When unset it is one hour. At least one second, since consumers apply it in whole seconds,
	// and at most 24 hours.
	// +optional
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('1s') && duration(self) <= duration('24h')",message="maxTokenLifetime must be at least 1s and at most 24h"
	MaxTokenLifetime *metav1.Duration `json:"maxTokenLifetime,omitempty"`

	// Disabled stops every consumer from accepting tokens from this issuer.
	// +optional
	Disabled bool `json:"disabled,omitempty"`
}

// ClaimValue is the exact string value a required claim must have.
// +kubebuilder:validation:MaxLength=512
type ClaimValue string

// OIDCIssuer is an OpenID Connect issuer and where its signing keys come from.
type OIDCIssuer struct {
	// IssuerURI is the issuer's identifier, compared exactly with a token's iss claim. It must start with
	// "https://" in lower case, use port 443, name a DNS host rather than an IP address, and carry no query,
	// fragment or user information.
	// +kubebuilder:validation:MinLength=9
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="issuerUri cannot be changed"
	// +kubebuilder:validation:XValidation:rule="self.startsWith('https://') && isURL(self) && url(self).getScheme() == 'https' && url(self).getPort() in ['', '443'] && size(url(self).getQuery()) == 0 && !self.contains('#') && !self.contains('@') && !self.startsWith('https://[') && !self.matches('^https://[0-9.]+([:/?].*)?$')",message="issuerUri must start with https:// in lower case, use port 443 and a DNS hostname rather than an IP address, and carry no query, fragment or user information"
	IssuerURI string `json:"issuerUri"`

	// JWKS says where the issuer's signing keys come from.
	JWKS JWKSSource `json:"jwks"`
}

// JWKSSource says where an issuer's signing keys come from.
//
// +kubebuilder:validation:XValidation:rule="self.source == 'ExplicitURL' ? (has(self.explicitUrl) && !has(self.inline)) : (self.source == 'Inline' ? (has(self.inline) && !has(self.explicitUrl)) : (!has(self.explicitUrl) && !has(self.inline)))",message="explicitUrl is set only for ExplicitURL, and inline only for Inline"
type JWKSSource struct {
	// Source is Discovery (the issuer's discovery document names the key set), ExplicitURL, or Inline.
	// +optional
	// +kubebuilder:default=Discovery
	Source JWKSSourceType `json:"source,omitempty"`

	// ExplicitURL is the key set's URL, under the same rules as issuerUri except that it may carry a query.
	// +optional
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:XValidation:rule="self.startsWith('https://') && isURL(self) && url(self).getScheme() == 'https' && url(self).getPort() in ['', '443'] && !self.contains('#') && !self.contains('@') && !self.startsWith('https://[') && !self.matches('^https://[0-9.]+([:/?].*)?$')",message="explicitUrl must start with https:// in lower case, use port 443 and a DNS hostname rather than an IP address, and carry no fragment or user information"
	ExplicitURL string `json:"explicitUrl,omitempty"`

	// Inline is a JSON Web Key Set document (RFC 7517), for issuers the control plane cannot reach. It holds
	// public keys only.
	// +optional
	// +kubebuilder:validation:MinLength=2
	// +kubebuilder:validation:MaxLength=32768
	// +kubebuilder:validation:XValidation:rule="!self.matches('(?i)\"(d|p|q|dp|dq|qi|oth|k)\"[[:space:]]*:')",message="inline must hold public keys only: remove the private key members (d, p, q, dp, dq, qi, oth, k) and rotate the key"
	Inline string `json:"inline,omitempty"`
}

// JWKSSourceType names where an issuer's signing keys come from.
// +kubebuilder:validation:Enum=Discovery;ExplicitURL;Inline
type JWKSSourceType string

const (
	// JWKSSourceDiscovery reads the key set's URL from the issuer's discovery document.
	JWKSSourceDiscovery JWKSSourceType = "Discovery"
	// JWKSSourceExplicitURL fetches the key set from explicitUrl.
	JWKSSourceExplicitURL JWKSSourceType = "ExplicitURL"
	// JWKSSourceInline takes the key set from inline, with no fetching.
	JWKSSourceInline JWKSSourceType = "Inline"
)

// WorkloadIdentityIssuerStatus is what consumers read.
type WorkloadIdentityIssuerStatus struct {
	// Issuer is the exact iss value tokens carry: spec.oidc.issuerUri.
	// +optional
	Issuer string `json:"issuer,omitempty"`

	// KeySet is the verified JSON Web Key Set: only the keys a token verifier can use, Ed25519 (EdDSA),
	// P-256 on the curve (ES256), and RSA of 2048 to 8192 bits with an odd exponent of at least 3 that fits
	// in 31 bits (RS256), with use "sig" or none and alg matching the key, each with a kid unique in the
	// set, and each with its public members only.
	// +optional
	KeySet string `json:"keySet,omitempty"`

	// KeySetGeneration increases each time KeySet changes.
	// +optional
	KeySetGeneration int64 `json:"keySetGeneration,omitempty"`

	// LastFetchTime is when the key set in KeySet was last obtained and verified: for a fetched key set, the
	// last successful fetch, even one that found the keys unchanged; for an inline key set, when KeySet last
	// changed.
	// +optional
	LastFetchTime *metav1.Time `json:"lastFetchTime,omitempty"`

	// JWKSURI is the URL the key set is fetched from: the jwks_uri of the issuer's discovery document, or
	// spec.oidc.jwks.explicitUrl. Empty for an inline key set.
	// +optional
	JWKSURI string `json:"jwksUri,omitempty"`

	// KeySetSource records how the last fetched key set was obtained, Discovery or ExplicitURL. It and JWKSURI can
	// remain after the keys expire. For pasted keys the controller leaves both empty; it never writes Inline.
	// +optional
	KeySetSource JWKSSourceType `json:"keySetSource,omitempty"`

	// LastAttemptTime is the controller's last recorded attempt to fetch the issuer's discovery document or key
	// set, whether or not it succeeded. LastFetchTime is the last success.
	// +optional
	LastAttemptTime *metav1.Time `json:"lastAttemptTime,omitempty"`

	// MaxTokenLifetime is the lifetime bound in effect: spec.maxTokenLifetime, or one hour when that is
	// unset.
	// +optional
	MaxTokenLifetime *metav1.Duration `json:"maxTokenLifetime,omitempty"`

	// RequiredClaims is spec.requiredClaims as of ObservedGeneration: the claims a token must carry with
	// exactly these string values.
	// +optional
	RequiredClaims map[string]ClaimValue `json:"requiredClaims,omitempty"`

	// ObservedGeneration is the spec generation this status describes.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions: Ready, DomainVerified, Disabled and InUse.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// WorkloadIdentityIssuer condition types and reasons, which consumers read from status.
const (
	// WorkloadIdentityIssuerReadyCondition is true when consumers may use the key set in status.
	WorkloadIdentityIssuerReadyCondition = "Ready"
	// WorkloadIdentityIssuerDomainVerifiedCondition is true when a Domain in the issuer's project names the
	// issuer's host exactly and is verified.
	WorkloadIdentityIssuerDomainVerifiedCondition = "DomainVerified"
	// WorkloadIdentityIssuerDisabledCondition is true when spec.disabled is set.
	WorkloadIdentityIssuerDisabledCondition = "Disabled"
	// WorkloadIdentityIssuerInUseCondition reports whether the controller last saw an enabled network rule in the
	// issuer's project referencing this issuer. It says nothing about whether that rule is accepted or the
	// issuer's keys are usable. It is set only while network rules are checked, and removed otherwise.
	WorkloadIdentityIssuerInUseCondition = "InUse"

	// WorkloadIdentityIssuerKeySetVerifiedReason sets Ready=True.
	WorkloadIdentityIssuerKeySetVerifiedReason = "KeySetVerified"
	// WorkloadIdentityIssuerKeysDroppedReason keeps Ready=True; the message names the unusable keys left out.
	WorkloadIdentityIssuerKeysDroppedReason = "KeysDropped"
	// WorkloadIdentityIssuerNoUsableKeysReason sets Ready=False.
	WorkloadIdentityIssuerNoUsableKeysReason = "NoUsableKeys"
	// WorkloadIdentityIssuerKeySourceNotSupportedReason sets Ready=False for a key source the controller does
	// not read.
	WorkloadIdentityIssuerKeySourceNotSupportedReason = "KeySourceNotSupported"
	// WorkloadIdentityIssuerDiscoveryFailedReason: the issuer's discovery document could not be fetched or
	// read. Ready stays True while the last key set is kept (see KeySetStale), and is False otherwise.
	WorkloadIdentityIssuerDiscoveryFailedReason = "DiscoveryFailed"
	// WorkloadIdentityIssuerDiscoveryIssuerMismatchReason: the discovery document names another issuer than
	// spec.oidc.issuerUri. Ready stays True while the last key set is kept, and is False otherwise.
	WorkloadIdentityIssuerDiscoveryIssuerMismatchReason = "DiscoveryIssuerMismatch"
	// WorkloadIdentityIssuerKeySetFetchFailedReason: the key set could not be fetched or read. Ready stays True
	// while the last key set is kept, and is False otherwise.
	WorkloadIdentityIssuerKeySetFetchFailedReason = "KeySetFetchFailed"
	// WorkloadIdentityIssuerKeySetStaleReason sets Ready=False: the last successful key fetch is older than the
	// controller keeps a key set, so KeySet is cleared.
	WorkloadIdentityIssuerKeySetStaleReason = "KeySetStale"
	// WorkloadIdentityIssuerDisabledReason sets Ready=False and Disabled=True.
	WorkloadIdentityIssuerDisabledReason = "Disabled"
	// WorkloadIdentityIssuerEnabledReason sets Disabled=False.
	WorkloadIdentityIssuerEnabledReason = "Enabled"
	// WorkloadIdentityIssuerDomainVerifiedReason sets DomainVerified=True.
	WorkloadIdentityIssuerDomainVerifiedReason = "DomainVerified"
	// WorkloadIdentityIssuerNoVerifiedDomainReason sets DomainVerified=False.
	WorkloadIdentityIssuerNoVerifiedDomainReason = "NoVerifiedDomain"
	// WorkloadIdentityIssuerDomainsUnreadableReason marks a DomainVerified that was True as Unknown after repeated
	// failures to list the project's Domains. Consumers relying on that earlier verification may keep relying on
	// it for up to 24 hours from the condition's lastTransitionTime. A missing lastTransitionTime, or a False
	// condition, gives no grace.
	WorkloadIdentityIssuerDomainsUnreadableReason = "DomainsUnreadable"
	// WorkloadIdentityIssuerNetworkRuleEnabledReason sets InUse=True.
	WorkloadIdentityIssuerNetworkRuleEnabledReason = "NetworkRuleEnabled"
	// WorkloadIdentityIssuerNoEnabledRuleReason sets InUse=False.
	WorkloadIdentityIssuerNoEnabledRuleReason = "NoEnabledRule"
	// WorkloadIdentityIssuerNotInUseReason sets Ready=False for an issuer whose keys come from its discovery
	// document or a URL while nothing needs them: no enabled network rule names it, and its host is not a
	// verified Domain. Its keys are not fetched, and KeySet is cleared.
	WorkloadIdentityIssuerNotInUseReason = "NotInUse"
)

// +kubebuilder:object:root=true

// WorkloadIdentityIssuerList contains a list of WorkloadIdentityIssuer.
type WorkloadIdentityIssuerList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []WorkloadIdentityIssuer `json:"items"`
}
