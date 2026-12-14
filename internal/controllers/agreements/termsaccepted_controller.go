package agreements

import (
	"context"
	"fmt"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"go.miloapis.com/milo/internal/agreements"
	agreementsv1alpha1 "go.miloapis.com/milo/pkg/apis/agreements/v1alpha1"
	iamv1alpha1 "go.miloapis.com/milo/pkg/apis/iam/v1alpha1"
	resourcemanagerv1alpha1 "go.miloapis.com/milo/pkg/apis/resourcemanager/v1alpha1"
)

// SubjectKind describes a kind of object that can owe documents: how to read
// it, list it, and reach its status conditions.
type SubjectKind struct {
	APIGroup string
	Kind     string
	// NewObject returns an empty object of the kind.
	NewObject func() client.Object
	// NewList returns an empty list of the kind.
	NewList func() client.ObjectList
	// Conditions returns a pointer to the object's status conditions.
	Conditions func(client.Object) *[]metav1.Condition
	// Names returns the names of the objects in a list of the kind.
	Names func(client.ObjectList) []string
}

// UserSubjectKind describes iam.miloapis.com User subjects.
func UserSubjectKind() SubjectKind {
	return SubjectKind{
		APIGroup:   iamv1alpha1.SchemeGroupVersion.Group,
		Kind:       "User",
		NewObject:  func() client.Object { return &iamv1alpha1.User{} },
		NewList:    func() client.ObjectList { return &iamv1alpha1.UserList{} },
		Conditions: func(o client.Object) *[]metav1.Condition { return &o.(*iamv1alpha1.User).Status.Conditions },
		Names: func(l client.ObjectList) []string {
			items := l.(*iamv1alpha1.UserList).Items
			names := make([]string, 0, len(items))
			for i := range items {
				names = append(names, items[i].Name)
			}
			return names
		},
	}
}

// OrganizationSubjectKind describes resourcemanager.miloapis.com
// Organization subjects.
func OrganizationSubjectKind() SubjectKind {
	return SubjectKind{
		APIGroup:  resourcemanagerv1alpha1.GroupVersion.Group,
		Kind:      "Organization",
		NewObject: func() client.Object { return &resourcemanagerv1alpha1.Organization{} },
		NewList:   func() client.ObjectList { return &resourcemanagerv1alpha1.OrganizationList{} },
		Conditions: func(o client.Object) *[]metav1.Condition {
			return &o.(*resourcemanagerv1alpha1.Organization).Status.Conditions
		},
		Names: func(l client.ObjectList) []string {
			items := l.(*resourcemanagerv1alpha1.OrganizationList).Items
			names := make([]string, 0, len(items))
			for i := range items {
				names = append(names, items[i].Name)
			}
			return names
		},
	}
}

// TermsAcceptedController sets the TermsAccepted condition on every subject
// of one kind, including subjects that never accepted anything, so a
// consumer can tell "not accepted" from "not computed".
//
// It writes the condition by read-modify-update of the subject's status and
// never by server-side apply. User and Organization conditions aren't
// declared as a map list, so an apply carrying only TermsAccepted would
// replace every other condition on the subject.
type TermsAcceptedController struct {
	Client client.Client
	// APIReader reads a subject from the API server after a write conflict,
	// so the retry doesn't repeat the stale cached copy. Nil means Client.
	APIReader client.Reader
	Kind      SubjectKind
	// Now returns the current time. Nil means time.Now.
	Now func() time.Time
}

// +kubebuilder:rbac:groups=agreements.miloapis.com,resources=documents,verbs=get;list;watch
// +kubebuilder:rbac:groups=agreements.miloapis.com,resources=documentrevisions,verbs=get;list;watch
// +kubebuilder:rbac:groups=agreements.miloapis.com,resources=documentacceptances,verbs=get;list;watch
// +kubebuilder:rbac:groups=iam.miloapis.com,resources=users,verbs=get;list;watch
// +kubebuilder:rbac:groups=iam.miloapis.com,resources=users/status,verbs=get;update
// +kubebuilder:rbac:groups=resourcemanager.miloapis.com,resources=organizations,verbs=get;list;watch
// +kubebuilder:rbac:groups=resourcemanager.miloapis.com,resources=organizations/status,verbs=get;update

// Reconcile computes the subject's TermsAccepted condition and writes it when
// it changed.
func (r *TermsAcceptedController) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	obj := r.Kind.NewObject()
	if err := r.Client.Get(ctx, req.NamespacedName, obj); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !obj.GetDeletionTimestamp().IsZero() {
		return ctrl.Result{}, nil
	}

	subject := agreements.Subject{APIGroup: r.Kind.APIGroup, Kind: r.Kind.Kind, Name: obj.GetName()}
	in := agreements.TermsInput{Now: clock(r.Now)}

	documents := &agreementsv1alpha1.DocumentList{}
	if err := r.Client.List(ctx, documents); err != nil {
		return ctrl.Result{}, fmt.Errorf("listing documents: %w", err)
	}
	in.Documents = documents.Items

	revisions := &agreementsv1alpha1.DocumentRevisionList{}
	if err := r.Client.List(ctx, revisions); err != nil {
		return ctrl.Result{}, fmt.Errorf("listing document revisions: %w", err)
	}
	in.Revisions = revisions.Items

	acceptances := &agreementsv1alpha1.DocumentAcceptanceList{}
	if err := r.Client.List(ctx, acceptances, client.MatchingFields{acceptanceSubjectIndex: subject.String()}); err != nil {
		return ctrl.Result{}, fmt.Errorf("listing acceptances of %s: %w", subject, err)
	}
	in.Acceptances = acceptances.Items

	condition := agreements.ComputeTermsAccepted(subject, in)

	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	attempt := 0
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		attempt++
		if attempt > 1 {
			obj = r.Kind.NewObject()
			if err := reader.Get(ctx, req.NamespacedName, obj); err != nil {
				return err
			}
		}
		condition.ObservedGeneration = obj.GetGeneration()
		if !meta.SetStatusCondition(r.Kind.Conditions(obj), condition) {
			return nil
		}
		logger.V(1).Info("updating TermsAccepted", "subject", subject.String(), "status", condition.Status, "reason", condition.Reason)
		return r.Client.Status().Update(ctx, obj)
	})
	if apierrors.IsNotFound(err) {
		return ctrl.Result{}, nil
	}
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("updating TermsAccepted on %s: %w", subject, err)
	}
	return ctrl.Result{}, nil
}

// SetupWithManager registers the controller with mgr.
//
// The controller reconciles a subject when it is created or changes, when an
// acceptance names it, and, for every subject of the kind, when any
// Document changes. The document controller updates a document's status
// when a revision takes effect, so that update is what re-evaluates every
// subject at a revision's effectiveDate. The fan-out goes through the
// controller's rate-limited work queue.
func (r *TermsAcceptedController) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(r.Kind.NewObject()).
		Watches(&agreementsv1alpha1.DocumentAcceptance{}, handler.EnqueueRequestsFromMapFunc(r.subjectOfAcceptance)).
		Watches(&agreementsv1alpha1.Document{}, handler.EnqueueRequestsFromMapFunc(r.allSubjects)).
		Named("agreements-termsaccepted-" + strings.ToLower(r.Kind.Kind)).
		Complete(r)
}

func (r *TermsAcceptedController) subjectOfAcceptance(_ context.Context, obj client.Object) []reconcile.Request {
	a, ok := obj.(*agreementsv1alpha1.DocumentAcceptance)
	if !ok || a.Spec.SubjectRef.APIGroup != r.Kind.APIGroup || a.Spec.SubjectRef.Kind != r.Kind.Kind {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: a.Spec.SubjectRef.Name}}}
}

func (r *TermsAcceptedController) allSubjects(ctx context.Context, _ client.Object) []reconcile.Request {
	list := r.Kind.NewList()
	if err := r.Client.List(ctx, list); err != nil {
		log.FromContext(ctx).Error(err, "listing subjects to recompute TermsAccepted", "kind", r.Kind.Kind)
		return nil
	}
	names := r.Kind.Names(list)
	requests := make([]reconcile.Request, 0, len(names))
	for _, name := range names {
		requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{Name: name}})
	}
	return requests
}
