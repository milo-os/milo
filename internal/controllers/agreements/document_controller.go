package agreements

import (
	"context"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"go.miloapis.com/milo/internal/agreements"
	agreementsv1alpha1 "go.miloapis.com/milo/pkg/apis/agreements/v1alpha1"
)

// DocumentController keeps each document's status.latestRevisionRef on its
// current revision: the highest version whose effectiveDate has passed. It
// requeues the document for the next scheduled effectiveDate, so the
// reference moves when that revision takes effect.
type DocumentController struct {
	Client client.Client
	// Now returns the current time. Nil means time.Now.
	Now func() time.Time
}

// +kubebuilder:rbac:groups=agreements.miloapis.com,resources=documents,verbs=get;list;watch
// +kubebuilder:rbac:groups=agreements.miloapis.com,resources=documents/status,verbs=get;update
// +kubebuilder:rbac:groups=agreements.miloapis.com,resources=documentrevisions,verbs=get;list;watch

// Reconcile sets status.latestRevisionRef and the Ready condition.
//
// When two revisions share the highest effective version, the controller
// refuses to pick one: it sets Ready to False with reason AmbiguousRevision
// and leaves latestRevisionRef where it was. The revision name rule makes
// that state impossible to reach through the API; it can only come from data
// stored before the rule.
func (r *DocumentController) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	doc := &agreementsv1alpha1.Document{}
	if err := r.Client.Get(ctx, req.NamespacedName, doc); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	revisions := &agreementsv1alpha1.DocumentRevisionList{}
	if err := r.Client.List(ctx, revisions, client.MatchingFields{revisionDocumentIndex: doc.Name}); err != nil {
		return ctrl.Result{}, fmt.Errorf("listing revisions of document %q: %w", doc.Name, err)
	}

	now := clock(r.Now)
	before := doc.Status.DeepCopy()
	ready := metav1.Condition{
		Type:               agreementsv1alpha1.DocumentReadyCondition,
		ObservedGeneration: doc.Generation,
	}
	current, err := agreements.CurrentRevision(revisions.Items, now)
	switch {
	case err != nil:
		ready.Status = metav1.ConditionFalse
		ready.Reason = agreementsv1alpha1.DocumentReasonAmbiguousRevision
		ready.Message = fmt.Sprintf("Can't choose the current revision: %v. Publish a higher version to replace them.", err)
	case current == nil:
		doc.Status.LatestRevisionRef = nil
		ready.Status = metav1.ConditionFalse
		ready.Reason = agreementsv1alpha1.DocumentReasonNoEffectiveRevision
		ready.Message = "No revision of this document has taken effect yet"
	default:
		doc.Status.LatestRevisionRef = &agreementsv1alpha1.LatestRevisionReference{
			Name:          current.Name,
			Version:       current.Spec.Version,
			EffectiveDate: current.Spec.EffectiveDate,
		}
		ready.Status = metav1.ConditionTrue
		ready.Reason = agreementsv1alpha1.DocumentReasonRevisionEffective
		ready.Message = fmt.Sprintf("Revision %s took effect at %s", current.Spec.Version, current.Spec.EffectiveDate.UTC().Format(time.RFC3339))
	}
	meta.SetStatusCondition(&doc.Status.Conditions, ready)

	result := ctrl.Result{}
	if next, ok := nextEffectiveDate(revisions.Items, now); ok {
		// Wake just after the date, so the revision is effective by then.
		result.RequeueAfter = next.Sub(now) + time.Second
	}

	if equality.Semantic.DeepEqual(before, &doc.Status) {
		return result, nil
	}
	if err := r.Client.Status().Update(ctx, doc); err != nil {
		return ctrl.Result{}, fmt.Errorf("updating status of document %q: %w", doc.Name, err)
	}
	return result, nil
}

// nextEffectiveDate returns the earliest effectiveDate after now.
func nextEffectiveDate(revisions []agreementsv1alpha1.DocumentRevision, now time.Time) (time.Time, bool) {
	var next time.Time
	found := false
	for _, r := range revisions {
		t := r.Spec.EffectiveDate.Time
		if t.After(now) && (!found || t.Before(next)) {
			next, found = t, true
		}
	}
	return next, found
}

// SetupWithManager registers the controller with mgr. A revision event
// reconciles the document the revision belongs to.
func (r *DocumentController) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&agreementsv1alpha1.Document{}).
		Watches(&agreementsv1alpha1.DocumentRevision{}, handler.EnqueueRequestsFromMapFunc(
			func(_ context.Context, obj client.Object) []reconcile.Request {
				rev, ok := obj.(*agreementsv1alpha1.DocumentRevision)
				if !ok || rev.Spec.DocumentRef.Name == "" {
					return nil
				}
				return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: rev.Spec.DocumentRef.Name}}}
			})).
		Named("agreements-document").
		Complete(r)
}
