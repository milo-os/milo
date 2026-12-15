package v1alpha1

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agreementsv1alpha1 "go.miloapis.com/milo/pkg/apis/agreements/v1alpha1"
)

// documentRefField is the selectable field that finds a document's
// revisions.
const documentRefField = "spec.documentRef.name"

var (
	documentGK           = agreementsv1alpha1.SchemeGroupVersion.WithKind("Document").GroupKind()
	documentRevisionGK   = agreementsv1alpha1.SchemeGroupVersion.WithKind("DocumentRevision").GroupKind()
	documentAcceptanceGK = agreementsv1alpha1.SchemeGroupVersion.WithKind("DocumentAcceptance").GroupKind()

	documentRevisionsGR   = schema.GroupResource{Group: agreementsv1alpha1.SchemeGroupVersion.Group, Resource: "documentrevisions"}
	documentAcceptancesGR = schema.GroupResource{Group: agreementsv1alpha1.SchemeGroupVersion.Group, Resource: "documentacceptances"}
	documentsGR           = schema.GroupResource{Group: agreementsv1alpha1.SchemeGroupVersion.Group, Resource: "documents"}
)

// listRevisions returns every revision of the named document, read from the
// API server.
func listRevisions(ctx context.Context, reader client.Reader, document string) ([]agreementsv1alpha1.DocumentRevision, error) {
	list := &agreementsv1alpha1.DocumentRevisionList{}
	if err := reader.List(ctx, list, client.MatchingFields{documentRefField: document}); err != nil {
		return nil, apierrors.NewInternalError(fmt.Errorf("listing revisions of document %q: %w", document, err))
	}
	return list.Items, nil
}
