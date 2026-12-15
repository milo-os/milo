package v1alpha1

// TermsAcceptedCondition is the condition type the agreements controller sets
// on the status of every User and Organization. It is True when the subject
// has accepted the current revision of every document it owes.
const TermsAcceptedCondition = "TermsAccepted"

// Reasons for the TermsAccepted condition.
const (
	// TermsAcceptedReasonAllAccepted: the subject accepted the current
	// revision of every document it owes.
	TermsAcceptedReasonAllAccepted = "AllAccepted"
	// TermsAcceptedReasonNoneRequired: no document is owed by the subject.
	TermsAcceptedReasonNoneRequired = "NoneRequired"
	// TermsAcceptedReasonAcceptancePending: the subject owes a document and
	// has accepted no revision of it.
	TermsAcceptedReasonAcceptancePending = "AcceptancePending"
	// TermsAcceptedReasonNewRevisionPending: the subject accepted another
	// revision of a document it owes, usually an earlier one, but not the
	// current one.
	TermsAcceptedReasonNewRevisionPending = "NewRevisionPending"
	// TermsAcceptedReasonAmbiguousRevision: two revisions of a document the
	// subject may owe share the highest version, so the current revision
	// can't be chosen. The condition stays False until staff publish a
	// higher version.
	TermsAcceptedReasonAmbiguousRevision = "AmbiguousRevision"
)

// Reasons for the Ready condition on Document and DocumentRevision.
const (
	// DocumentReasonRevisionEffective: the document has a current revision.
	DocumentReasonRevisionEffective = "RevisionEffective"
	// DocumentReasonNoEffectiveRevision: no revision of the document has
	// taken effect yet.
	DocumentReasonNoEffectiveRevision = "NoEffectiveRevision"
	// DocumentReasonAmbiguousRevision: two revisions share the highest
	// effective version, so the controller refuses to pick one.
	DocumentReasonAmbiguousRevision = "AmbiguousRevision"
	// DocumentRevisionReasonContentHashed: the revision's content hash is
	// recorded in its status.
	DocumentRevisionReasonContentHashed = "ContentHashed"
)
