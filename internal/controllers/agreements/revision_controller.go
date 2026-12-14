package agreements

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agreementsv1alpha1 "go.miloapis.com/milo/pkg/apis/agreements/v1alpha1"
)

// DocumentRevisionController records each revision's content hash in its
// status and marks it Ready. A revision's spec can't change, so each
// revision needs this once.
type DocumentRevisionController struct {
	Client client.Client
}

// +kubebuilder:rbac:groups=agreements.miloapis.com,resources=documentrevisions,verbs=get;list;watch
// +kubebuilder:rbac:groups=agreements.miloapis.com,resources=documentrevisions/status,verbs=get;update

// Reconcile sets status.contentHash and the Ready condition.
func (r *DocumentRevisionController) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	rev := &agreementsv1alpha1.DocumentRevision{}
	if err := r.Client.Get(ctx, req.NamespacedName, rev); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	hash := agreementsv1alpha1.ContentHash(rev.Spec.Content.Data)
	changed := rev.Status.ContentHash != hash
	rev.Status.ContentHash = hash
	if meta.SetStatusCondition(&rev.Status.Conditions, metav1.Condition{
		Type:               agreementsv1alpha1.DocumentRevisionReadyCondition,
		Status:             metav1.ConditionTrue,
		Reason:             agreementsv1alpha1.DocumentRevisionReasonContentHashed,
		Message:            "The content hash is recorded in status.contentHash",
		ObservedGeneration: rev.Generation,
	}) {
		changed = true
	}
	if !changed {
		return ctrl.Result{}, nil
	}
	if err := r.Client.Status().Update(ctx, rev); err != nil {
		return ctrl.Result{}, fmt.Errorf("updating status of revision %q: %w", rev.Name, err)
	}
	return ctrl.Result{}, nil
}

// SetupWithManager registers the controller with mgr.
func (r *DocumentRevisionController) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&agreementsv1alpha1.DocumentRevision{}).
		Named("agreements-documentrevision").
		Complete(r)
}
