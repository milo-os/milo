package agreements

import (
	"fmt"
	"sort"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	agreementsv1alpha1 "go.miloapis.com/milo/pkg/apis/agreements/v1alpha1"
)

// organizationAPIGroup and organizationKind identify the Organization subject
// kind, the only kind a Document's appliesTo can name.
const (
	organizationAPIGroup = "resourcemanager.miloapis.com"
	organizationKind     = "Organization"
)

// Subject identifies a User or Organization whose TermsAccepted condition is
// computed.
type Subject struct {
	APIGroup string
	Kind     string
	Name     string
}

func (s Subject) String() string {
	return s.APIGroup + "/" + s.Kind + "/" + s.Name
}

// SubjectKey is the index key of an acceptance's subject: API group, kind,
// and name joined by slashes.
func SubjectKey(ref agreementsv1alpha1.SubjectReference) string {
	return Subject{APIGroup: ref.APIGroup, Kind: ref.Kind, Name: ref.Name}.String()
}

// TermsInput is everything TermsAccepted is computed from.
type TermsInput struct {
	// Documents is every Document.
	Documents []agreementsv1alpha1.Document
	// Revisions is every DocumentRevision of those documents.
	Revisions []agreementsv1alpha1.DocumentRevision
	// Acceptances is every DocumentAcceptance whose subject is the subject
	// being computed. Acceptances of other subjects are ignored.
	Acceptances []agreementsv1alpha1.DocumentAcceptance
	// Now is the time against which effective dates are compared.
	Now time.Time
}

// pendingDocument is a document the subject owes and hasn't accepted.
type pendingDocument struct {
	document string
	reason   string
	message  string
}

// reasonRank orders the False reasons: the condition reports the most
// severe reason among the pending documents.
var reasonRank = map[string]int{
	agreementsv1alpha1.TermsAcceptedReasonAmbiguousRevision:  3,
	agreementsv1alpha1.TermsAcceptedReasonNewRevisionPending: 2,
	agreementsv1alpha1.TermsAcceptedReasonAcceptancePending:  1,
}

// ComputeTermsAccepted returns the TermsAccepted condition for subject. It
// leaves ObservedGeneration and LastTransitionTime unset; the caller fills
// them in.
//
// A document counts toward the subject when it:
//   - has requiresAcceptance set,
//   - applies to the subject: no appliesTo, or appliesTo lists the subject
//     when the subject is an Organization,
//   - isn't superseded by another document that applies to the subject, and
//   - has a current revision (the highest version whose effectiveDate has
//     passed) whose expectedSubjectKinds lists the subject's kind.
//
// The subject has accepted a counted document only by accepting its current
// revision, so a subject that accepted an earlier revision reads False until
// it accepts the current one. When two revisions share the highest effective
// version, the document's current revision can't be chosen; if any of its
// effective revisions lists the subject's kind, the condition is False with
// reason AmbiguousRevision, because the acceptance webhook refuses every
// acceptance of that document until staff publish a higher version.
func ComputeTermsAccepted(subject Subject, in TermsInput) metav1.Condition {
	revisionsByDocument := map[string][]agreementsv1alpha1.DocumentRevision{}
	documentOfRevision := map[string]string{}
	for _, r := range in.Revisions {
		revisionsByDocument[r.Spec.DocumentRef.Name] = append(revisionsByDocument[r.Spec.DocumentRef.Name], r)
		documentOfRevision[r.Name] = r.Spec.DocumentRef.Name
	}

	// The revisions the subject accepted, and the documents they belong to.
	acceptedRevisions := map[string]bool{}
	acceptedDocuments := map[string]bool{}
	for _, a := range in.Acceptances {
		ref := a.Spec.SubjectRef
		if ref.APIGroup != subject.APIGroup || ref.Kind != subject.Kind || ref.Name != subject.Name {
			continue
		}
		acceptedRevisions[a.Spec.DocumentRevisionRef.Name] = true
		if doc, ok := documentOfRevision[a.Spec.DocumentRevisionRef.Name]; ok {
			acceptedDocuments[doc] = true
		}
	}

	// Documents superseded by another document that applies to the subject.
	superseded := map[string]bool{}
	for i := range in.Documents {
		d := &in.Documents[i]
		if d.Spec.Supersedes != nil && appliesTo(d, subject) {
			superseded[d.Spec.Supersedes.Name] = true
		}
	}

	documents := make([]*agreementsv1alpha1.Document, 0, len(in.Documents))
	for i := range in.Documents {
		documents = append(documents, &in.Documents[i])
	}
	sort.Slice(documents, func(i, j int) bool { return documents[i].Name < documents[j].Name })

	var pending []pendingDocument
	owed := 0
	for _, d := range documents {
		if !d.Spec.RequiresAcceptance || !appliesTo(d, subject) || superseded[d.Name] {
			continue
		}
		revisions := revisionsByDocument[d.Name]
		current, err := CurrentRevision(revisions, in.Now)
		if err != nil {
			if anyEffectiveListsKind(revisions, subject, in.Now) {
				owed++
				pending = append(pending, pendingDocument{
					document: d.Name,
					reason:   agreementsv1alpha1.TermsAcceptedReasonAmbiguousRevision,
					message:  fmt.Sprintf("%s can't be accepted until staff publish a higher version: %v", d.Name, err),
				})
			}
			continue
		}
		if current == nil || !listsKind(current, subject) {
			continue
		}
		owed++
		switch {
		case acceptedRevisions[current.Name]:
		case acceptedDocuments[d.Name]:
			pending = append(pending, pendingDocument{
				document: d.Name,
				reason:   agreementsv1alpha1.TermsAcceptedReasonNewRevisionPending,
				message:  fmt.Sprintf("%s %s is effective and has not been accepted; another revision of it was", d.Name, current.Spec.Version),
			})
		default:
			pending = append(pending, pendingDocument{
				document: d.Name,
				reason:   agreementsv1alpha1.TermsAcceptedReasonAcceptancePending,
				message:  fmt.Sprintf("%s %s is effective and has not been accepted", d.Name, current.Spec.Version),
			})
		}
	}

	if len(pending) == 0 {
		if owed == 0 {
			return metav1.Condition{
				Type:    agreementsv1alpha1.TermsAcceptedCondition,
				Status:  metav1.ConditionTrue,
				Reason:  agreementsv1alpha1.TermsAcceptedReasonNoneRequired,
				Message: fmt.Sprintf("No document requires acceptance from this %s", subject.Kind),
			}
		}
		return metav1.Condition{
			Type:    agreementsv1alpha1.TermsAcceptedCondition,
			Status:  metav1.ConditionTrue,
			Reason:  agreementsv1alpha1.TermsAcceptedReasonAllAccepted,
			Message: fmt.Sprintf("The current revision of each of the %d required document(s) is accepted", owed),
		}
	}

	reason := pending[0].reason
	messages := make([]string, 0, len(pending))
	for _, p := range pending {
		if reasonRank[p.reason] > reasonRank[reason] {
			reason = p.reason
		}
		messages = append(messages, p.message)
	}
	return metav1.Condition{
		Type:    agreementsv1alpha1.TermsAcceptedCondition,
		Status:  metav1.ConditionFalse,
		Reason:  reason,
		Message: strings.Join(messages, "; "),
	}
}

// appliesTo reports whether d applies to subject. A document without
// appliesTo applies to everyone. A document with appliesTo is a
// customer-specific agreement and applies only to the organizations it
// lists, never to a User.
func appliesTo(d *agreementsv1alpha1.Document, subject Subject) bool {
	if d.Spec.AppliesTo == nil {
		return true
	}
	if subject.APIGroup != organizationAPIGroup || subject.Kind != organizationKind {
		return false
	}
	for _, org := range d.Spec.AppliesTo.Organizations {
		if org == subject.Name {
			return true
		}
	}
	return false
}

// listsKind reports whether r's expectedSubjectKinds lists the subject's kind.
func listsKind(r *agreementsv1alpha1.DocumentRevision, subject Subject) bool {
	for _, k := range r.Spec.ExpectedSubjectKinds {
		if k.APIGroup == subject.APIGroup && k.Kind == subject.Kind {
			return true
		}
	}
	return false
}

func anyEffectiveListsKind(revisions []agreementsv1alpha1.DocumentRevision, subject Subject, now time.Time) bool {
	for i := range revisions {
		if !revisions[i].Spec.EffectiveDate.After(now) && listsKind(&revisions[i], subject) {
			return true
		}
	}
	return false
}
