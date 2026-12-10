package identity

import (
	"fmt"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"go.miloapis.com/milo/pkg/apis/identity/v1alpha1"
)

// Install registers the identity API group versions into the provided scheme,
// along with FieldLabelConversionFuncs for any selectors served by aggregated
// apiservers under this group. Without these registrations the milo aggregator
// pre-rejects requests with the default "is not a known field selector" error
// before proxying them to the backing apiserver.
func Install(scheme *runtime.Scheme) {
	v1alpha1.AddToScheme(scheme)

	_ = scheme.AddFieldLabelConversionFunc(
		schema.GroupVersionKind{
			Group:   v1alpha1.SchemeGroupVersion.Group,
			Version: v1alpha1.SchemeGroupVersion.Version,
			Kind:    "ServiceAccountKey",
		},
		func(label, value string) (string, string, error) {
			switch label {
			case "spec.serviceAccountUserName", "metadata.name", "metadata.namespace":
				return label, value, nil
			default:
				return "", "", nil
			}
		},
	)

	// Sessions, UserIdentities, and Passkeys are listed by callers (e.g.
	// fraud-operator, staff-portal) using status.userUID=<uid> for
	// cross-user lookups. The auth-provider-zitadel aggregated apiserver
	// consumes this selector behind a SAR-gated REST handler, but the
	// request never reaches it without this registration on the milo
	// aggregator.
	//
	// Any other label is an error, which the apiserver returns as a 400
	// naming the label. Returning ("", "", nil) instead would drop the term,
	// and a selector with no terms left matches everything, so a client
	// filtering on a label Milo doesn't know would get the full list.
	userScopedSelector := func(label, value string) (string, string, error) {
		switch label {
		case "status.userUID", "metadata.name", "metadata.namespace":
			return label, value, nil
		default:
			return "", "", fmt.Errorf("field label not supported: %s", label)
		}
	}

	// Sessions also accept status.active=true and status.recent=true, which
	// the auth-provider-zitadel handler uses to return only live sessions
	// and the sessions created inside the provider's recent window, 14 days
	// by default (cloud-portal's Active Sessions page). They are kept off
	// userScopedSelector so UserIdentity and Passkey don't advertise
	// selectors their backends don't serve.
	sessionSelector := func(label, value string) (string, string, error) {
		if label == "status.active" || label == "status.recent" {
			return label, value, nil
		}
		return userScopedSelector(label, value)
	}

	_ = scheme.AddFieldLabelConversionFunc(
		schema.GroupVersionKind{
			Group:   v1alpha1.SchemeGroupVersion.Group,
			Version: v1alpha1.SchemeGroupVersion.Version,
			Kind:    "Session",
		},
		sessionSelector,
	)

	_ = scheme.AddFieldLabelConversionFunc(
		schema.GroupVersionKind{
			Group:   v1alpha1.SchemeGroupVersion.Group,
			Version: v1alpha1.SchemeGroupVersion.Version,
			Kind:    "UserIdentity",
		},
		userScopedSelector,
	)

	_ = scheme.AddFieldLabelConversionFunc(
		schema.GroupVersionKind{
			Group:   v1alpha1.SchemeGroupVersion.Group,
			Version: v1alpha1.SchemeGroupVersion.Version,
			Kind:    "Passkey",
		},
		userScopedSelector,
	)
}
