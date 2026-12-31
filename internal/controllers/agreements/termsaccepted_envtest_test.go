package agreements

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	agreementsv1alpha1 "go.miloapis.com/milo/pkg/apis/agreements/v1alpha1"
	iamv1alpha1 "go.miloapis.com/milo/pkg/apis/iam/v1alpha1"
	resourcemanagerv1alpha1 "go.miloapis.com/milo/pkg/apis/resourcemanager/v1alpha1"
)

// startAgreements runs the agreements controllers in a manager against an API
// server with Milo's agreements, iam, and resourcemanager CRDs, and returns a
// client that reads from the API server. No admission webhook runs, so tests
// fill in the fields the webhooks would.
func startAgreements(t *testing.T) (context.Context, client.Client) {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("KUBEBUILDER_ASSETS must be set in CI; this test needs an envtest API server")
		}
		t.Skip("KUBEBUILDER_ASSETS is not set; run setup-envtest to provide an envtest API server")
	}
	root := filepath.Join("..", "..", "..")
	testEnv := &envtest.Environment{
		CRDDirectoryPaths: []string{
			filepath.Join(root, "config", "crd", "bases", "agreements"),
			filepath.Join(root, "config", "crd", "bases", "iam"),
			filepath.Join(root, "config", "crd", "bases", "resourcemanager"),
		},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := testEnv.Start()
	require.NoError(t, err)
	t.Cleanup(func() { _ = testEnv.Stop() })

	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, agreementsv1alpha1.AddToScheme(scheme))
	require.NoError(t, iamv1alpha1.AddToScheme(scheme))
	require.NoError(t, resourcemanagerv1alpha1.AddToScheme(scheme))

	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		// Controller names are global; allow running the test more than once.
		Controller: config.Controller{SkipNameValidation: ptr.To(true)},
	})
	require.NoError(t, err)
	enabled, err := SetupWithManagerIfEnabled(mgr, enabledGates(t))
	require.NoError(t, err)
	require.True(t, enabled, "the agreements controllers were not registered with the gate on")

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = mgr.Start(ctx) }()

	c, err := client.New(cfg, client.Options{Scheme: scheme})
	require.NoError(t, err)
	return ctx, c
}

// TestTermsAcceptedEndToEnd covers the lifecycle the design asks of
// TermsAccepted: a new subject gets the condition before accepting anything,
// accepting turns it True, a newer revision turns it False when it takes
// effect, and the subject's other conditions survive every write.
func TestTermsAcceptedEndToEnd(t *testing.T) {
	ctx, c := startAgreements(t)

	// A user with a condition another controller owns.
	user := &iamv1alpha1.User{ObjectMeta: metav1.ObjectMeta{Name: "alice"}, Spec: iamv1alpha1.UserSpec{Email: "alice@example.com"}}
	require.NoError(t, c.Create(ctx, user))
	// The controllers already run, so TermsAccepted may land on the user first.
	require.NoError(t, retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := c.Get(ctx, client.ObjectKeyFromObject(user), user); err != nil {
			return err
		}
		meta.SetStatusCondition(&user.Status.Conditions, metav1.Condition{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Reconciled"})
		return c.Status().Update(ctx, user)
	}))

	org := &resourcemanagerv1alpha1.Organization{ObjectMeta: metav1.ObjectMeta{Name: "acme"}, Spec: resourcemanagerv1alpha1.OrganizationSpec{Type: "Standard"}}
	require.NoError(t, c.Create(ctx, org))

	// The Privacy Policy, owed by users only.
	privacy := document("privacy-policy")
	require.NoError(t, c.Create(ctx, privacy))
	v1 := revision("privacy-policy", "v1.0.0", time.Now().Add(-time.Hour), userKind)
	v1.Spec.ExpectedAccepterKinds = []agreementsv1alpha1.AccepterKind{{APIGroup: "iam.miloapis.com", Kind: "User"}}
	require.NoError(t, c.Create(ctx, v1))

	waitFor(t, ctx, c, user, "a new user owes the Privacy Policy", metav1.ConditionFalse, agreementsv1alpha1.TermsAcceptedReasonAcceptancePending)
	waitFor(t, ctx, c, org, "an organization doesn't owe a User-only document", metav1.ConditionTrue, agreementsv1alpha1.TermsAcceptedReasonNoneRequired)

	require.NoError(t, c.Create(ctx, userAcceptance(v1, "alice")))
	waitFor(t, ctx, c, user, "accepting the current revision", metav1.ConditionTrue, agreementsv1alpha1.TermsAcceptedReasonAllAccepted)

	// v2 takes effect a few seconds from now; the document controller's
	// requeue moves latestRevisionRef, and that re-evaluates every user.
	v2 := revision("privacy-policy", "v2.0.0", time.Now().Add(3*time.Second), userKind)
	v2.Spec.ExpectedAccepterKinds = v1.Spec.ExpectedAccepterKinds
	require.NoError(t, c.Create(ctx, v2))
	waitFor(t, ctx, c, user, "a newer revision taking effect", metav1.ConditionFalse, agreementsv1alpha1.TermsAcceptedReasonNewRevisionPending)

	got := &agreementsv1alpha1.Document{}
	require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "privacy-policy"}, got))
	require.NotNil(t, got.Status.LatestRevisionRef)
	require.Equal(t, v2.Name, got.Status.LatestRevisionRef.Name)

	rev := &agreementsv1alpha1.DocumentRevision{}
	require.NoError(t, c.Get(ctx, types.NamespacedName{Name: v2.Name}, rev))
	require.Equal(t, agreementsv1alpha1.ContentHash(v2.Spec.Content.Data), rev.Status.ContentHash)

	require.NoError(t, c.Create(ctx, userAcceptance(v2, "alice")))
	waitFor(t, ctx, c, user, "accepting the new revision", metav1.ConditionTrue, agreementsv1alpha1.TermsAcceptedReasonAllAccepted)

	final := &iamv1alpha1.User{}
	require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "alice"}, final))
	require.NotNil(t, meta.FindStatusCondition(final.Status.Conditions, "Ready"), "the user's Ready condition was replaced")
}

// TestTermsAcceptedDroppedSubjectKind checks that a subject stops owing a
// document when a newer revision no longer lists the subject's kind. Nothing
// about the subject changes, so only the document's move to that revision can
// recompute its condition.
func TestTermsAcceptedDroppedSubjectKind(t *testing.T) {
	ctx, c := startAgreements(t)

	user := &iamv1alpha1.User{ObjectMeta: metav1.ObjectMeta{Name: "alice"}, Spec: iamv1alpha1.UserSpec{Email: "alice@example.com"}}
	require.NoError(t, c.Create(ctx, user))
	org := &resourcemanagerv1alpha1.Organization{ObjectMeta: metav1.ObjectMeta{Name: "acme"}, Spec: resourcemanagerv1alpha1.OrganizationSpec{Type: "Standard"}}
	require.NoError(t, c.Create(ctx, org))

	accepters := []agreementsv1alpha1.AccepterKind{{APIGroup: "iam.miloapis.com", Kind: "User"}}
	publish := func(version agreementsv1alpha1.DocumentVersion, kinds ...agreementsv1alpha1.SubjectKind) {
		t.Helper()
		rev := revision("terms-of-service", version, time.Now().Add(-time.Hour), kinds...)
		rev.Spec.ExpectedAccepterKinds = accepters
		require.NoError(t, c.Create(ctx, rev))
	}

	require.NoError(t, c.Create(ctx, document("terms-of-service")))
	publish("v1.0.0", userKind, orgKind)
	waitFor(t, ctx, c, user, "v1 lists User", metav1.ConditionFalse, agreementsv1alpha1.TermsAcceptedReasonAcceptancePending)
	waitFor(t, ctx, c, org, "v1 lists Organization", metav1.ConditionFalse, agreementsv1alpha1.TermsAcceptedReasonAcceptancePending)

	publish("v2.0.0", orgKind)
	waitFor(t, ctx, c, user, "v2 drops User", metav1.ConditionTrue, agreementsv1alpha1.TermsAcceptedReasonNoneRequired)
	waitFor(t, ctx, c, org, "v2 still lists Organization", metav1.ConditionFalse, agreementsv1alpha1.TermsAcceptedReasonAcceptancePending)

	publish("v3.0.0", userKind)
	waitFor(t, ctx, c, org, "v3 drops Organization", metav1.ConditionTrue, agreementsv1alpha1.TermsAcceptedReasonNoneRequired)
	waitFor(t, ctx, c, user, "v3 lists User again", metav1.ConditionFalse, agreementsv1alpha1.TermsAcceptedReasonAcceptancePending)
}

// userAcceptance builds an acceptance with every field the webhooks would
// fill in.
func userAcceptance(rev *agreementsv1alpha1.DocumentRevision, user string) *agreementsv1alpha1.DocumentAcceptance {
	a := acceptance(rev, userKind, user)
	a.Spec.DocumentRevisionRef.ContentHash = agreementsv1alpha1.ContentHash(rev.Spec.Content.Data)
	a.Spec.AccepterRef = &agreementsv1alpha1.AccepterReference{APIGroup: "iam.miloapis.com", Kind: "User", Name: user}
	acceptedAt := metav1.Now()
	a.Spec.AcceptedAt = &acceptedAt
	a.Spec.Context.Method = agreementsv1alpha1.AcceptanceMethodWeb
	a.Spec.Signature.Type = agreementsv1alpha1.SignatureTypeCheckbox
	return a
}

func waitFor(t *testing.T, ctx context.Context, c client.Client, obj client.Object, what string, status metav1.ConditionStatus, reason string) {
	t.Helper()
	key := client.ObjectKeyFromObject(obj)
	var last *metav1.Condition
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		fresh := obj.DeepCopyObject().(client.Object)
		require.NoError(t, c.Get(ctx, key, fresh))
		var conditions []metav1.Condition
		switch o := fresh.(type) {
		case *iamv1alpha1.User:
			conditions = o.Status.Conditions
		case *resourcemanagerv1alpha1.Organization:
			conditions = o.Status.Conditions
		}
		last = meta.FindStatusCondition(conditions, agreementsv1alpha1.TermsAcceptedCondition)
		if last != nil && last.Status == status && last.Reason == reason {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("%s: TermsAccepted on %s = %+v, want %s/%s", what, key.Name, last, status, reason)
}
