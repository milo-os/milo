// Package agreements holds the controllers that keep the derived state of
// agreements.miloapis.com current: each revision's content hash, each
// document's current revision, and the TermsAccepted condition on every User
// and Organization.
package agreements

import (
	"context"
	"fmt"
	"time"

	"k8s.io/component-base/featuregate"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"go.miloapis.com/milo/internal/agreements"
	agreementsv1alpha1 "go.miloapis.com/milo/pkg/apis/agreements/v1alpha1"
	"go.miloapis.com/milo/pkg/features"
)

const (
	// revisionDocumentIndex indexes revisions by the document they belong
	// to. It uses the selectable field's name, so a cached list and a list
	// sent to the API server select the same way.
	revisionDocumentIndex = "spec.documentRef.name"
	// acceptanceSubjectIndex indexes acceptances by subject, as
	// agreements.SubjectKey builds it.
	acceptanceSubjectIndex = "agreements.miloapis.com/subject"
)

// SetupWithManagerIfEnabled calls SetupWithManager when the Agreements
// feature gate is enabled, and registers nothing otherwise. It reports
// whether it registered the controllers.
func SetupWithManagerIfEnabled(mgr ctrl.Manager, gates featuregate.FeatureGate) (bool, error) {
	if !gates.Enabled(features.Agreements) {
		return false, nil
	}
	return true, SetupWithManager(mgr)
}

// SetupWithManager registers the cache indexes the agreements controllers
// share and starts the revision, document, and TermsAccepted controllers.
func SetupWithManager(mgr ctrl.Manager) error {
	ctx := context.Background()
	if err := mgr.GetFieldIndexer().IndexField(ctx, &agreementsv1alpha1.DocumentRevision{}, revisionDocumentIndex, indexRevisionByDocument); err != nil {
		return fmt.Errorf("indexing revisions by document: %w", err)
	}
	if err := mgr.GetFieldIndexer().IndexField(ctx, &agreementsv1alpha1.DocumentAcceptance{}, acceptanceSubjectIndex, indexAcceptanceBySubject); err != nil {
		return fmt.Errorf("indexing acceptances by subject: %w", err)
	}

	if err := (&DocumentRevisionController{Client: mgr.GetClient()}).SetupWithManager(mgr); err != nil {
		return err
	}
	if err := (&DocumentController{Client: mgr.GetClient()}).SetupWithManager(mgr); err != nil {
		return err
	}
	for _, kind := range []SubjectKind{UserSubjectKind(), OrganizationSubjectKind()} {
		c := &TermsAcceptedController{
			Client:    mgr.GetClient(),
			APIReader: mgr.GetAPIReader(),
			Kind:      kind,
		}
		if err := c.SetupWithManager(mgr); err != nil {
			return err
		}
	}
	return nil
}

func indexRevisionByDocument(obj client.Object) []string {
	r, ok := obj.(*agreementsv1alpha1.DocumentRevision)
	if !ok || r.Spec.DocumentRef.Name == "" {
		return nil
	}
	return []string{r.Spec.DocumentRef.Name}
}

func indexAcceptanceBySubject(obj client.Object) []string {
	a, ok := obj.(*agreementsv1alpha1.DocumentAcceptance)
	if !ok {
		return nil
	}
	return []string{agreements.SubjectKey(a.Spec.SubjectRef)}
}

// clock returns now, or time.Now when now is nil.
func clock(now func() time.Time) time.Time {
	if now == nil {
		return time.Now()
	}
	return now()
}
