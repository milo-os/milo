// Package features defines feature gates for the Milo API server.
//
// Feature gates follow the Kubernetes pattern for managing feature lifecycle:
//   - Alpha: Disabled by default, may be removed without notice
//   - Beta: Enabled by default, API may change
//   - GA: Enabled by default, stable
//
// Usage:
//
//	import (
//	    utilfeature "k8s.io/apiserver/pkg/util/feature"
//	    "go.miloapis.com/milo/pkg/features"
//	)
//
//	if utilfeature.DefaultFeatureGate.Enabled(features.EventsProxy) {
//	    // feature is enabled
//	}
package features

import (
	"k8s.io/apimachinery/pkg/util/runtime"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	"k8s.io/component-base/featuregate"
)

const (
	// EventsProxy enables forwarding Kubernetes Events (core/v1.Event) to the
	// Activity service instead of storing them in etcd. This provides multi-tenant
	// event storage with automatic scope injection.
	//
	// owner: @datum-cloud/platform
	// alpha: v0.1.0
	EventsProxy featuregate.Feature = "EventsProxy"

	// Passkeys enables the identity.miloapis.com/v1alpha1 Passkey virtual API
	// that proxies to an external identity provider for listing WebAuthn
	// passkey credentials (read-only).
	//
	// owner: @datum-cloud/platform
	// alpha: v0.32.0
	Passkeys featuregate.Feature = "Passkeys"

	// Sessions enables the identity.miloapis.com/v1alpha1 Session virtual API
	// that proxies to an external identity provider for session management.
	//
	// owner: @datum-cloud/platform
	// alpha: v0.1.0
	// ga: v0.2.0
	Sessions featuregate.Feature = "Sessions"

	// UserIdentities enables the identity.miloapis.com/v1alpha1 UserIdentity
	// virtual API that proxies to an external identity provider.
	//
	// owner: @datum-cloud/platform
	// alpha: v0.1.0
	// ga: v0.2.0
	UserIdentities featuregate.Feature = "UserIdentities"

	// DiscoveryContextFilter enables parent-context-aware filtering of API
	// discovery responses. When enabled, resources tagged with the
	// discovery.miloapis.com/parent-contexts CRD annotation are hidden from
	// discovery in contexts where they don't apply (e.g. Organization-only
	// resources are hidden at the User context). Platform context requests
	// are never filtered.
	//
	// owner: @datum-cloud/platform
	// alpha: v0.1.0
	DiscoveryContextFilter featuregate.Feature = "DiscoveryContextFilter"

	// ServiceAccountKeys enables the identity.miloapis.com/v1alpha1 ServiceAccountKey
	// virtual API that proxies to an external identity provider for service account key management.
	//
	// owner: @datum-cloud/platform
	// alpha: v0.1.0
	ServiceAccountKeys featuregate.Feature = "ServiceAccountKeys"

	// UnifiedOrganizations enables unified organization behavior: system-assigned org
	// names (generateName org- prefix), onboarding reconciliation, and deprecated
	// spec.type is ignored/stripped. When disabled, legacy Personal/Standard types
	// and user-chosen organization names are supported.
	//
	// owner: @datum-cloud/platform
	// alpha: v0.1.0
	UnifiedOrganizations featuregate.Feature = "UnifiedOrganizations"

	// MemberJoinedEmails emails every organization owner when someone joins
	// the organization by accepting a UserInvitation. The controller manager's
	// --organization-member-joined-email-template must also name an installed
	// EmailTemplate.
	//
	// owner: @datum-cloud/platform
	// alpha: v0.1.0
	MemberJoinedEmails featuregate.Feature = "MemberJoinedEmails"

	// EmailDomainJoining lets organization owners offer membership to everyone
	// at an email domain that a Domain in one of the organization's projects
	// verifies (Organization spec.emailDomainJoining). Offers are
	// UserInvitations, and accepting one requires a verified email address.
	//
	// owner: @datum-cloud/platform
	// alpha: v0.1.0
	EmailDomainJoining featuregate.Feature = "EmailDomainJoining"

	// ProjectSuspension enables project suspension and lifecycle controls.
	//
	// owner: @datum-cloud/platform
	// alpha: v0.1.0
	ProjectSuspension featuregate.Feature = "ProjectSuspension"

	// GarbageCollectorServedTypes makes the garbage collector watch in each
	// project only the types that project serves, as Milo's discovery-context
	// registry declares them (milo#834).
	//
	// Like EmailVerifiedGate, it selects between two behaviours. Disabled, every
	// project watches the root's types, and the collector counts what narrowing
	// would drop: garbagecollector_unserved_objects,
	// garbagecollector_unserved_owned_objects and
	// garbagecollector_unserved_owners_with_dependents. Enabled, it narrows, and
	// holds a dependent whose owner's kind the project does not serve.
	//
	// Enable it in an estate only when all three gauges read 0 for every type:
	// an object they count would lose its collection.
	//
	// owner: @datum-cloud/platform
	// alpha: v0.36.14
	GarbageCollectorServedTypes featuregate.Feature = "GarbageCollectorServedTypes"

	// EmailVerifiedGate makes EmailVerificationEnforcement deny, rather than
	// only observe.
	//
	// This gate selects between two behaviours, not between running and not
	// running. The plugin always evaluates: disabled it counts what it would
	// have denied and admits, enabled it denies. That is affordable because the
	// verdict is a map lookup on the request's own identity — an earlier
	// version read it from a User resource behind an informer cache, and that
	// version needed a gate to avoid paying for the cache while idle. Same
	// name, opposite reason.
	//
	// Read milo_email_verification_denials_total{enforced="false"} before
	// enabling: it is the population that will start being denied.
	//
	// owner: @datum-cloud/platform
	// alpha: v0.1.0
	EmailVerifiedGate featuregate.Feature = "EmailVerifiedGate"

	// OrganizationOnboardingGate makes the Project webhook deny, rather than
	// only observe, creating a Project in an organization that has not finished
	// onboarding: contact information, a billing account, and a payment method
	// or payment terms. Existing Projects are not affected.
	//
	// Like EmailVerifiedGate, it selects between two behaviours. Disabled, the
	// webhook admits and counts what it would have denied in
	// milo_organization_onboarding_denials_total{enforced="false"}. Read that
	// before enabling: it is the population that will start being denied.
	//
	// owner: @datum-cloud/platform
	// alpha: v0.40.0
	OrganizationOnboardingGate featuregate.Feature = "OrganizationOnboardingGate"

	// Agreements starts the controller manager's agreements controllers: each
	// DocumentRevision's content hash, each Document's current revision, and
	// the TermsAccepted condition on every User and Organization. The
	// agreements API, its roles, and its policies are served either way.
	//
	// Enable it once the documents users must accept are loaded. Until then
	// every User and Organization would read TermsAccepted=True with reason
	// NoneRequired.
	//
	// owner: @datum-cloud/platform
	// alpha: v0.43.0
	Agreements featuregate.Feature = "Agreements"
)

func init() {
	runtime.Must(utilfeature.DefaultMutableFeatureGate.Add(defaultFeatureGates))
}

// defaultFeatureGates defines the default state of Milo feature gates.
// Features are listed in alphabetical order.
var defaultFeatureGates = map[featuregate.Feature]featuregate.FeatureSpec{
	Agreements: {
		Default:    false,
		PreRelease: featuregate.Alpha,
	},
	DiscoveryContextFilter: {
		Default:    false,
		PreRelease: featuregate.Alpha,
	},
	EmailDomainJoining: {
		Default:    false,
		PreRelease: featuregate.Alpha,
	},
	EmailVerifiedGate: {
		Default:    false,
		PreRelease: featuregate.Alpha,
	},
	EventsProxy: {
		Default:    false,
		PreRelease: featuregate.Alpha,
	},
	GarbageCollectorServedTypes: {
		Default:    false,
		PreRelease: featuregate.Alpha,
	},
	MemberJoinedEmails: {
		Default:    false,
		PreRelease: featuregate.Alpha,
	},
	OrganizationOnboardingGate: {
		Default:    false,
		PreRelease: featuregate.Alpha,
	},
	Passkeys: {
		Default:    false,
		PreRelease: featuregate.Alpha,
	},
	ProjectSuspension: {
		Default:    false,
		PreRelease: featuregate.Alpha,
	},
	ServiceAccountKeys: {
		Default:    false,
		PreRelease: featuregate.Alpha,
	},
	Sessions: {
		Default:    true,
		PreRelease: featuregate.GA,
	},
	UnifiedOrganizations: {
		Default:    false,
		PreRelease: featuregate.Alpha,
	},
	UserIdentities: {
		Default:    true,
		PreRelease: featuregate.GA,
	},
}
