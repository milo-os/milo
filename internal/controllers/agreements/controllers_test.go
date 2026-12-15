package agreements

import (
	"context"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agreementsv1alpha1 "go.miloapis.com/milo/pkg/apis/agreements/v1alpha1"
	iamv1alpha1 "go.miloapis.com/milo/pkg/apis/iam/v1alpha1"
	resourcemanagerv1alpha1 "go.miloapis.com/milo/pkg/apis/resourcemanager/v1alpha1"
)

var (
	now    = time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	past   = now.Add(-30 * 24 * time.Hour)
	future = now.Add(6 * time.Hour)

	userKind = agreementsv1alpha1.SubjectKind{APIGroup: "iam.miloapis.com", Kind: "User"}
	orgKind  = agreementsv1alpha1.SubjectKind{APIGroup: "resourcemanager.miloapis.com", Kind: "Organization"}
)

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		agreementsv1alpha1.AddToScheme,
		iamv1alpha1.AddToScheme,
		resourcemanagerv1alpha1.AddToScheme,
	} {
		if err := add(s); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func newClient(t *testing.T, funcs *interceptor.Funcs, objs ...client.Object) client.Client {
	t.Helper()
	b := fake.NewClientBuilder().
		WithScheme(testScheme(t)).
		WithObjects(objs...).
		WithStatusSubresource(
			&agreementsv1alpha1.Document{},
			&agreementsv1alpha1.DocumentRevision{},
			&iamv1alpha1.User{},
			&resourcemanagerv1alpha1.Organization{},
		).
		WithIndex(&agreementsv1alpha1.DocumentRevision{}, revisionDocumentIndex, indexRevisionByDocument).
		WithIndex(&agreementsv1alpha1.DocumentAcceptance{}, acceptanceSubjectIndex, indexAcceptanceBySubject)
	if funcs != nil {
		b = b.WithInterceptorFuncs(*funcs)
	}
	return b.Build()
}

func document(name string) *agreementsv1alpha1.Document {
	d := &agreementsv1alpha1.Document{}
	d.Name = name
	d.Spec.Title = name
	d.Spec.DocumentType = "TermsOfService"
	d.Spec.RequiresAcceptance = true
	return d
}

func revision(document string, v agreementsv1alpha1.DocumentVersion, effective time.Time, kinds ...agreementsv1alpha1.SubjectKind) *agreementsv1alpha1.DocumentRevision {
	r := &agreementsv1alpha1.DocumentRevision{}
	r.Name = agreementsv1alpha1.RevisionName(document, v)
	r.Spec.DocumentRef.Name = document
	r.Spec.Version = v
	r.Spec.EffectiveDate = metav1.NewTime(effective)
	r.Spec.Content = agreementsv1alpha1.DocumentRevisionContent{Format: agreementsv1alpha1.ContentFormatMarkdown, Data: "# " + string(v)}
	r.Spec.ExpectedSubjectKinds = kinds
	return r
}

func acceptance(revision *agreementsv1alpha1.DocumentRevision, kind agreementsv1alpha1.SubjectKind, subject string) *agreementsv1alpha1.DocumentAcceptance {
	a := &agreementsv1alpha1.DocumentAcceptance{}
	ref := agreementsv1alpha1.SubjectReference{APIGroup: kind.APIGroup, Kind: kind.Kind, Name: subject}
	a.Name = agreementsv1alpha1.AcceptanceName(revision.Name, ref, subject)
	a.Spec.DocumentRevisionRef = agreementsv1alpha1.DocumentRevisionReference{Name: revision.Name, Version: revision.Spec.Version}
	a.Spec.SubjectRef = ref
	return a
}

func TestDocumentRevisionControllerRecordsContentHash(t *testing.T) {
	rev := revision("privacy-policy", "v1.0.0", past, userKind)
	c := newClient(t, nil, rev)
	r := &DocumentRevisionController{Client: c}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: rev.Name}}); err != nil {
		t.Fatal(err)
	}
	got := &agreementsv1alpha1.DocumentRevision{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: rev.Name}, got); err != nil {
		t.Fatal(err)
	}
	if want := agreementsv1alpha1.ContentHash(rev.Spec.Content.Data); got.Status.ContentHash != want {
		t.Errorf("contentHash = %q, want %q", got.Status.ContentHash, want)
	}
	if !meta.IsStatusConditionTrue(got.Status.Conditions, agreementsv1alpha1.DocumentRevisionReadyCondition) {
		t.Errorf("Ready isn't True: %+v", got.Status.Conditions)
	}
}

func reconcileDocument(t *testing.T, objs ...client.Object) (*agreementsv1alpha1.Document, ctrl.Result) {
	t.Helper()
	c := newClient(t, nil, objs...)
	r := &DocumentController{Client: c, Now: func() time.Time { return now }}
	name := objs[0].GetName()
	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
	if err != nil {
		t.Fatal(err)
	}
	got := &agreementsv1alpha1.Document{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: name}, got); err != nil {
		t.Fatal(err)
	}
	return got, res
}

func TestDocumentControllerPicksCurrentRevision(t *testing.T) {
	v1 := revision("privacy-policy", "v1.0.0", past, userKind)
	v2 := revision("privacy-policy", "v2.0.0", past.Add(time.Hour), userKind)
	v3 := revision("privacy-policy", "v3.0.0", future, userKind)
	other := revision("terms-of-service", "v9.0.0", past, orgKind)

	got, res := reconcileDocument(t, document("privacy-policy"), v1, v2, v3, other)

	ref := got.Status.LatestRevisionRef
	if ref == nil || ref.Name != v2.Name || ref.Version != "v2.0.0" {
		t.Fatalf("latestRevisionRef = %+v, want %s", ref, v2.Name)
	}
	ready := meta.FindStatusCondition(got.Status.Conditions, agreementsv1alpha1.DocumentReadyCondition)
	if ready == nil || ready.Status != metav1.ConditionTrue || ready.Reason != agreementsv1alpha1.DocumentReasonRevisionEffective {
		t.Errorf("Ready = %+v, want True/RevisionEffective", ready)
	}
	// Requeued for v3's effective date.
	if want := future.Sub(now) + time.Second; res.RequeueAfter != want {
		t.Errorf("RequeueAfter = %s, want %s", res.RequeueAfter, want)
	}
}

func TestDocumentControllerWithoutEffectiveRevision(t *testing.T) {
	got, res := reconcileDocument(t, document("privacy-policy"), revision("privacy-policy", "v1.0.0", future, userKind))
	if got.Status.LatestRevisionRef != nil {
		t.Errorf("latestRevisionRef = %+v, want nil", got.Status.LatestRevisionRef)
	}
	ready := meta.FindStatusCondition(got.Status.Conditions, agreementsv1alpha1.DocumentReadyCondition)
	if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != agreementsv1alpha1.DocumentReasonNoEffectiveRevision {
		t.Errorf("Ready = %+v, want False/NoEffectiveRevision", ready)
	}
	if res.RequeueAfter == 0 {
		t.Error("not requeued for the scheduled revision")
	}
}

func TestDocumentControllerRefusesTie(t *testing.T) {
	doc := document("privacy-policy")
	v1 := revision("privacy-policy", "v1.0.0", past, userKind)
	// Keep the last good reference; a tie must not move or clear it.
	doc.Status.LatestRevisionRef = &agreementsv1alpha1.LatestRevisionReference{Name: v1.Name, Version: v1.Spec.Version, EffectiveDate: v1.Spec.EffectiveDate}
	tieA := revision("privacy-policy", "v2.0.0", past.Add(time.Hour), userKind)
	tieB := revision("privacy-policy", "v2.0.0", past.Add(time.Hour), userKind)
	tieB.Name = "privacy-policy-legacy"

	got, _ := reconcileDocument(t, doc, v1, tieA, tieB)

	ready := meta.FindStatusCondition(got.Status.Conditions, agreementsv1alpha1.DocumentReadyCondition)
	if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != agreementsv1alpha1.DocumentReasonAmbiguousRevision {
		t.Errorf("Ready = %+v, want False/AmbiguousRevision", ready)
	}
	if ref := got.Status.LatestRevisionRef; ref == nil || ref.Name != v1.Name {
		t.Errorf("latestRevisionRef = %+v, want it left on %s", ref, v1.Name)
	}
}

func TestTermsAcceptedKeepsOtherConditions(t *testing.T) {
	user := &iamv1alpha1.User{}
	user.Name = "alice"
	user.Generation = 3
	ready := metav1.Condition{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Reconciled", LastTransitionTime: metav1.NewTime(past)}
	user.Status.Conditions = []metav1.Condition{ready}

	c := newClient(t, nil, user, document("privacy-policy"), revision("privacy-policy", "v1.0.0", past, userKind))
	r := &TermsAcceptedController{Client: c, Kind: UserSubjectKind(), Now: func() time.Time { return now }}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "alice"}}); err != nil {
		t.Fatal(err)
	}

	got := &iamv1alpha1.User{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "alice"}, got); err != nil {
		t.Fatal(err)
	}
	if kept := meta.FindStatusCondition(got.Status.Conditions, "Ready"); kept == nil || kept.Status != metav1.ConditionTrue || kept.Reason != "Reconciled" {
		t.Errorf("Ready condition not kept: %+v", got.Status.Conditions)
	}
	terms := meta.FindStatusCondition(got.Status.Conditions, agreementsv1alpha1.TermsAcceptedCondition)
	if terms == nil || terms.Status != metav1.ConditionFalse || terms.Reason != agreementsv1alpha1.TermsAcceptedReasonAcceptancePending {
		t.Fatalf("TermsAccepted = %+v, want False/AcceptancePending", terms)
	}
	if terms.ObservedGeneration != got.Generation {
		t.Errorf("observedGeneration = %d, want %d", terms.ObservedGeneration, got.Generation)
	}
}

func TestTermsAcceptedForOrganization(t *testing.T) {
	org := &resourcemanagerv1alpha1.Organization{}
	org.Name = "acme"
	terms := revision("terms-of-service", "v1.0.0", past, orgKind)
	privacy := revision("privacy-policy", "v1.0.0", past, userKind)

	c := newClient(t, nil, org,
		document("terms-of-service"), terms,
		document("privacy-policy"), privacy,
		acceptance(terms, orgKind, "acme"),
	)
	r := &TermsAcceptedController{Client: c, Kind: OrganizationSubjectKind(), Now: func() time.Time { return now }}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "acme"}}); err != nil {
		t.Fatal(err)
	}
	got := &resourcemanagerv1alpha1.Organization{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "acme"}, got); err != nil {
		t.Fatal(err)
	}
	cond := meta.FindStatusCondition(got.Status.Conditions, agreementsv1alpha1.TermsAcceptedCondition)
	if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != agreementsv1alpha1.TermsAcceptedReasonAllAccepted {
		t.Errorf("TermsAccepted = %+v, want True/AllAccepted (the Privacy Policy lists only User)", cond)
	}
}

// A conflict on the first write is retried against a fresh read, and the
// condition another writer added in between survives.
func TestTermsAcceptedRetriesConflictWithoutClobbering(t *testing.T) {
	user := &iamv1alpha1.User{}
	user.Name = "alice"

	conflicted := false
	funcs := &interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, subResource string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if !conflicted {
				conflicted = true
				// Another controller writes its condition first.
				other := &iamv1alpha1.User{}
				if err := c.Get(ctx, client.ObjectKeyFromObject(obj), other); err != nil {
					return err
				}
				meta.SetStatusCondition(&other.Status.Conditions, metav1.Condition{Type: "ContactSynced", Status: metav1.ConditionTrue, Reason: "Synced"})
				if err := c.Status().Update(ctx, other); err != nil {
					return err
				}
			}
			return c.SubResource(subResource).Update(ctx, obj, opts...)
		},
	}
	c := newClient(t, funcs, user)
	r := &TermsAcceptedController{Client: c, Kind: UserSubjectKind(), Now: func() time.Time { return now }}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "alice"}}); err != nil {
		t.Fatal(err)
	}
	got := &iamv1alpha1.User{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "alice"}, got); err != nil {
		t.Fatal(err)
	}
	if meta.FindStatusCondition(got.Status.Conditions, "ContactSynced") == nil {
		t.Errorf("the other writer's condition was lost: %+v", got.Status.Conditions)
	}
	if cond := meta.FindStatusCondition(got.Status.Conditions, agreementsv1alpha1.TermsAcceptedCondition); cond == nil || cond.Reason != agreementsv1alpha1.TermsAcceptedReasonNoneRequired {
		t.Errorf("TermsAccepted = %+v, want True/NoneRequired", cond)
	}
}

func TestTermsAcceptedMappers(t *testing.T) {
	alice := &iamv1alpha1.User{}
	alice.Name = "alice"
	bob := &iamv1alpha1.User{}
	bob.Name = "bob"
	c := newClient(t, nil, alice, bob)
	r := &TermsAcceptedController{Client: c, Kind: UserSubjectKind()}

	rev := revision("privacy-policy", "v1.0.0", past, userKind)
	if got := r.subjectOfAcceptance(context.Background(), acceptance(rev, userKind, "alice")); len(got) != 1 || got[0].Name != "alice" {
		t.Errorf("user acceptance maps to %v, want alice", got)
	}
	if got := r.subjectOfAcceptance(context.Background(), acceptance(rev, orgKind, "alice")); len(got) != 0 {
		t.Errorf("organization acceptance maps to %v, want nothing", got)
	}
	if got := r.allSubjects(context.Background(), document("privacy-policy")); len(got) != 2 {
		t.Errorf("a document change enqueues %v, want every user", got)
	}
}
