package app

import (
	"testing"

	authorizationv1 "k8s.io/api/authorization/v1"
)

// The organization webhooks create a SubjectAccessReview through the manager's
// client, which refuses any type its scheme does not know.
func TestSchemeKnowsSubjectAccessReview(t *testing.T) {
	gvks, _, err := Scheme.ObjectKinds(&authorizationv1.SubjectAccessReview{})
	if err != nil {
		t.Fatalf("SubjectAccessReview is not registered in the controller manager scheme: %v", err)
	}
	if len(gvks) == 0 {
		t.Fatal("SubjectAccessReview has no kind in the controller manager scheme")
	}
}
