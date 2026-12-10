package agreements

import (
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	agreementsv1alpha1 "go.miloapis.com/milo/pkg/apis/agreements/v1alpha1"
)

var (
	termsNow = time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	past     = termsNow.Add(-30 * 24 * time.Hour)
	recent   = termsNow.Add(-24 * time.Hour)
	future   = termsNow.Add(24 * time.Hour)

	userKind = agreementsv1alpha1.SubjectKind{APIGroup: "iam.miloapis.com", Kind: "User"}
	orgKind  = agreementsv1alpha1.SubjectKind{APIGroup: "resourcemanager.miloapis.com", Kind: "Organization"}

	alice = Subject{APIGroup: "iam.miloapis.com", Kind: "User", Name: "alice"}
	acme  = Subject{APIGroup: "resourcemanager.miloapis.com", Kind: "Organization", Name: "acme"}
)

func doc(name string, requires bool) agreementsv1alpha1.Document {
	d := agreementsv1alpha1.Document{}
	d.Name = name
	d.Spec.RequiresAcceptance = requires
	return d
}

// docRev builds a revision named by the revision name rule.
func docRev(document string, v agreementsv1alpha1.DocumentVersion, effective time.Time, kinds ...agreementsv1alpha1.SubjectKind) agreementsv1alpha1.DocumentRevision {
	r := agreementsv1alpha1.DocumentRevision{}
	r.Name = agreementsv1alpha1.RevisionName(document, v)
	r.Spec.DocumentRef.Name = document
	r.Spec.Version = v
	r.Spec.EffectiveDate = metav1.NewTime(effective)
	r.Spec.ExpectedSubjectKinds = kinds
	return r
}

func accept(s Subject, revision agreementsv1alpha1.DocumentRevision) agreementsv1alpha1.DocumentAcceptance {
	a := agreementsv1alpha1.DocumentAcceptance{}
	a.Spec.DocumentRevisionRef.Name = revision.Name
	a.Spec.DocumentRevisionRef.Version = revision.Spec.Version
	a.Spec.SubjectRef = agreementsv1alpha1.SubjectReference{APIGroup: s.APIGroup, Kind: s.Kind, Name: s.Name}
	return a
}

func TestComputeTermsAccepted(t *testing.T) {
	privacy := doc("privacy-policy", true)
	terms := doc("terms-of-service", true)
	privacyV1 := docRev("privacy-policy", "v1.0.0", past, userKind)
	privacyV2 := docRev("privacy-policy", "v2.0.0", recent, userKind)
	privacyV3Scheduled := docRev("privacy-policy", "v3.0.0", future, userKind)
	termsV1 := docRev("terms-of-service", "v1.0.0", past, orgKind)

	restricted := doc("acme-dpa", true)
	restricted.Spec.AppliesTo = &agreementsv1alpha1.DocumentAppliesTo{Organizations: []string{"acme"}}
	restrictedV1 := docRev("acme-dpa", "v1.0.0", past, orgKind)

	privacyNew := doc("privacy-policy-2027", true)
	privacyNew.Spec.Supersedes = &agreementsv1alpha1.DocumentReference{Name: "privacy-policy"}
	privacyNewV1 := docRev("privacy-policy-2027", "v1.0.0", past, userKind)

	// Two revisions with one version, from data stored before the name rule.
	tieA := docRev("privacy-policy", "v2.0.0", recent, userKind)
	tieB := docRev("privacy-policy", "v2.0.0", recent, userKind)
	tieB.Name = "privacy-policy-v2-0-0-legacy"

	cases := []struct {
		name        string
		subject     Subject
		in          TermsInput
		wantStatus  metav1.ConditionStatus
		wantReason  string
		wantMessage string
	}{
		{
			name:    "accepted the current revision",
			subject: alice,
			in: TermsInput{
				Documents:   []agreementsv1alpha1.Document{privacy},
				Revisions:   []agreementsv1alpha1.DocumentRevision{privacyV1, privacyV2},
				Acceptances: []agreementsv1alpha1.DocumentAcceptance{accept(alice, privacyV2)},
			},
			wantStatus: metav1.ConditionTrue,
			wantReason: agreementsv1alpha1.TermsAcceptedReasonAllAccepted,
		},
		{
			name:    "never accepted",
			subject: alice,
			in: TermsInput{
				Documents: []agreementsv1alpha1.Document{privacy},
				Revisions: []agreementsv1alpha1.DocumentRevision{privacyV1, privacyV2},
			},
			wantStatus:  metav1.ConditionFalse,
			wantReason:  agreementsv1alpha1.TermsAcceptedReasonAcceptancePending,
			wantMessage: "privacy-policy v2.0.0 is effective and has not been accepted",
		},
		{
			name:    "accepted an older revision only",
			subject: alice,
			in: TermsInput{
				Documents:   []agreementsv1alpha1.Document{privacy},
				Revisions:   []agreementsv1alpha1.DocumentRevision{privacyV1, privacyV2},
				Acceptances: []agreementsv1alpha1.DocumentAcceptance{accept(alice, privacyV1)},
			},
			wantStatus:  metav1.ConditionFalse,
			wantReason:  agreementsv1alpha1.TermsAcceptedReasonNewRevisionPending,
			wantMessage: "privacy-policy v2.0.0 is effective",
		},
		{
			name:    "a scheduled revision isn't owed before its effective date",
			subject: alice,
			in: TermsInput{
				Documents:   []agreementsv1alpha1.Document{privacy},
				Revisions:   []agreementsv1alpha1.DocumentRevision{privacyV2, privacyV3Scheduled},
				Acceptances: []agreementsv1alpha1.DocumentAcceptance{accept(alice, privacyV2)},
			},
			wantStatus: metav1.ConditionTrue,
			wantReason: agreementsv1alpha1.TermsAcceptedReasonAllAccepted,
		},
		{
			name:    "accepting only a scheduled revision doesn't cover the current one",
			subject: alice,
			in: TermsInput{
				Documents:   []agreementsv1alpha1.Document{privacy},
				Revisions:   []agreementsv1alpha1.DocumentRevision{privacyV2, privacyV3Scheduled},
				Acceptances: []agreementsv1alpha1.DocumentAcceptance{accept(alice, privacyV3Scheduled)},
			},
			wantStatus: metav1.ConditionFalse,
			wantReason: agreementsv1alpha1.TermsAcceptedReasonNewRevisionPending,
		},
		{
			name:    "a user doesn't owe a document whose current revision lists only Organization",
			subject: alice,
			in: TermsInput{
				Documents: []agreementsv1alpha1.Document{terms},
				Revisions: []agreementsv1alpha1.DocumentRevision{termsV1},
			},
			wantStatus: metav1.ConditionTrue,
			wantReason: agreementsv1alpha1.TermsAcceptedReasonNoneRequired,
		},
		{
			name:    "an organization owes only the documents whose current revision lists Organization",
			subject: acme,
			in: TermsInput{
				Documents: []agreementsv1alpha1.Document{privacy, terms},
				Revisions: []agreementsv1alpha1.DocumentRevision{privacyV2, termsV1},
			},
			wantStatus:  metav1.ConditionFalse,
			wantReason:  agreementsv1alpha1.TermsAcceptedReasonAcceptancePending,
			wantMessage: "terms-of-service v1.0.0 is effective and has not been accepted",
		},
		{
			name:    "the kinds come from the current revision, not an earlier one",
			subject: acme,
			in: TermsInput{
				Documents: []agreementsv1alpha1.Document{privacy},
				Revisions: []agreementsv1alpha1.DocumentRevision{
					docRev("privacy-policy", "v1.0.0", past, orgKind),
					privacyV2,
				},
			},
			wantStatus: metav1.ConditionTrue,
			wantReason: agreementsv1alpha1.TermsAcceptedReasonNoneRequired,
		},
		{
			name:    "a document that doesn't require acceptance isn't owed",
			subject: alice,
			in: TermsInput{
				Documents: []agreementsv1alpha1.Document{doc("privacy-policy", false)},
				Revisions: []agreementsv1alpha1.DocumentRevision{privacyV2},
			},
			wantStatus: metav1.ConditionTrue,
			wantReason: agreementsv1alpha1.TermsAcceptedReasonNoneRequired,
		},
		{
			name:    "a document with no effective revision isn't owed",
			subject: alice,
			in: TermsInput{
				Documents: []agreementsv1alpha1.Document{privacy},
				Revisions: []agreementsv1alpha1.DocumentRevision{privacyV3Scheduled},
			},
			wantStatus: metav1.ConditionTrue,
			wantReason: agreementsv1alpha1.TermsAcceptedReasonNoneRequired,
		},
		{
			name:    "a tie at the highest effective version fails closed",
			subject: alice,
			in: TermsInput{
				Documents:   []agreementsv1alpha1.Document{privacy},
				Revisions:   []agreementsv1alpha1.DocumentRevision{privacyV1, tieA, tieB},
				Acceptances: []agreementsv1alpha1.DocumentAcceptance{accept(alice, tieA)},
			},
			wantStatus:  metav1.ConditionFalse,
			wantReason:  agreementsv1alpha1.TermsAcceptedReasonAmbiguousRevision,
			wantMessage: "both have version v2.0.0",
		},
		{
			name:    "a tie in a document of another kind is ignored",
			subject: acme,
			in: TermsInput{
				Documents: []agreementsv1alpha1.Document{privacy},
				Revisions: []agreementsv1alpha1.DocumentRevision{tieA, tieB},
			},
			wantStatus: metav1.ConditionTrue,
			wantReason: agreementsv1alpha1.TermsAcceptedReasonNoneRequired,
		},
		{
			name:    "the most severe reason wins when several documents are pending",
			subject: alice,
			in: TermsInput{
				Documents:   []agreementsv1alpha1.Document{privacy, doc("aup", true)},
				Revisions:   []agreementsv1alpha1.DocumentRevision{privacyV1, privacyV2, docRev("aup", "v1.0.0", past, userKind)},
				Acceptances: []agreementsv1alpha1.DocumentAcceptance{accept(alice, privacyV1)},
			},
			wantStatus:  metav1.ConditionFalse,
			wantReason:  agreementsv1alpha1.TermsAcceptedReasonNewRevisionPending,
			wantMessage: "aup v1.0.0 is effective and has not been accepted; privacy-policy v2.0.0",
		},
		{
			name:    "another subject's acceptance doesn't count",
			subject: alice,
			in: TermsInput{
				Documents: []agreementsv1alpha1.Document{privacy},
				Revisions: []agreementsv1alpha1.DocumentRevision{privacyV2},
				Acceptances: []agreementsv1alpha1.DocumentAcceptance{
					accept(Subject{APIGroup: "iam.miloapis.com", Kind: "User", Name: "bob"}, privacyV2),
				},
			},
			wantStatus: metav1.ConditionFalse,
			wantReason: agreementsv1alpha1.TermsAcceptedReasonAcceptancePending,
		},
		{
			name:    "a document with appliesTo is owed by the organizations it lists",
			subject: acme,
			in: TermsInput{
				Documents: []agreementsv1alpha1.Document{restricted},
				Revisions: []agreementsv1alpha1.DocumentRevision{restrictedV1},
			},
			wantStatus: metav1.ConditionFalse,
			wantReason: agreementsv1alpha1.TermsAcceptedReasonAcceptancePending,
		},
		{
			name:    "a document with appliesTo isn't owed by other organizations",
			subject: Subject{APIGroup: acme.APIGroup, Kind: acme.Kind, Name: "globex"},
			in: TermsInput{
				Documents: []agreementsv1alpha1.Document{restricted},
				Revisions: []agreementsv1alpha1.DocumentRevision{restrictedV1},
			},
			wantStatus: metav1.ConditionTrue,
			wantReason: agreementsv1alpha1.TermsAcceptedReasonNoneRequired,
		},
		{
			name:    "a superseded document isn't owed",
			subject: alice,
			in: TermsInput{
				Documents:   []agreementsv1alpha1.Document{privacy, privacyNew},
				Revisions:   []agreementsv1alpha1.DocumentRevision{privacyV2, privacyNewV1},
				Acceptances: []agreementsv1alpha1.DocumentAcceptance{accept(alice, privacyNewV1)},
			},
			wantStatus: metav1.ConditionTrue,
			wantReason: agreementsv1alpha1.TermsAcceptedReasonAllAccepted,
		},
		{
			name:       "no documents at all",
			subject:    acme,
			in:         TermsInput{},
			wantStatus: metav1.ConditionTrue,
			wantReason: agreementsv1alpha1.TermsAcceptedReasonNoneRequired,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.in.Now = termsNow
			got := ComputeTermsAccepted(c.subject, c.in)
			if got.Type != agreementsv1alpha1.TermsAcceptedCondition {
				t.Errorf("type = %q, want %q", got.Type, agreementsv1alpha1.TermsAcceptedCondition)
			}
			if got.Status != c.wantStatus || got.Reason != c.wantReason {
				t.Errorf("got %s/%s (%q), want %s/%s", got.Status, got.Reason, got.Message, c.wantStatus, c.wantReason)
			}
			if !strings.Contains(got.Message, c.wantMessage) {
				t.Errorf("message %q doesn't contain %q", got.Message, c.wantMessage)
			}
		})
	}
}
