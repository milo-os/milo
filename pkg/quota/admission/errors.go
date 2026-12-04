package admission

import (
	"errors"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"go.miloapis.com/milo/pkg/quota/engine"
)

// errAlreadyGranted is a sentinel returned by createResourceClaim when an
// existing ResourceClaim with the predetermined name already has a Granted
// condition set to True. Its capacity was reserved on a prior admission pass
// and still applies to this resource, so admission can allow the request
// without registering a watch waiter or issuing a new Create. Callers
// compare against this value with == (the sentinel is never wrapped).
var errAlreadyGranted = errors.New("ResourceClaim already granted")

// claimFailureKind classifies why a ResourceClaim could not be resolved to a
// Granted outcome during admission. It lets the admission plugin produce a
// distinct, actionable user-facing message for each root cause rather than
// collapsing every failure into "Insufficient quota".
type claimFailureKind int

const (
	// claimFailureDenied indicates the AllowanceBucketController rejected the
	// claim because there was not enough available capacity. This is the only
	// case where "Insufficient quota" is accurate.
	claimFailureDenied claimFailureKind = iota

	// claimFailureTimeout indicates the claim was created but did not reach a
	// final Granted condition within the admission plugin's watch timeout.
	// Typical causes: bucket controller still reconciling, grants still
	// propagating, or a slow control plane.
	claimFailureTimeout

	// claimFailureConflict indicates that another evaluation holds the
	// claim's deterministic name: a pending claim younger than the abandonment
	// window. The caller should retry.
	claimFailureConflict

	// claimFailureInternal covers template render failures, a claim deleted
	// or a watch failed while the request waited, a claim delete that failed
	// for a reason other than a lost precondition, dynamic client errors, a
	// caller's cancel, and anything else that is not attributable to quota
	// capacity.
	claimFailureInternal

	// claimFailureMisconfigured indicates the ClaimCreationPolicy cannot enforce
	// quota for the triggering resource as written — e.g. it targets a
	// cluster-scoped resource but does not pin a ResourceClaim namespace. The
	// request can't succeed until an operator corrects the policy, so it is kept
	// distinct from transient internal errors (which advise "try again").
	claimFailureMisconfigured

	// claimFailureChanged indicates that the claim at the deterministic name
	// changed between the plugin's read and its write: a delete lost its UID
	// or resourceVersion precondition (409 Conflict), or a create found the
	// name taken again (409 AlreadyExists). A concurrent request or the
	// claim's controller made the change; no earlier attempt is being cleaned
	// up. The caller should retry.
	claimFailureChanged
)

// claimFailure is the structured error returned from the claim creation/wait
// pipeline. It carries a classification so the admission plugin can surface a
// tailored message to the caller while still preserving the underlying error
// for logs and traces.
type claimFailure struct {
	kind    claimFailureKind
	reason  string // machine-readable reason (e.g. condition reason)
	message string // user-facing message fragment (e.g. denial message)
	cause   error  // wrapped error for logging/tracing
}

func (e *claimFailure) Error() string {
	switch {
	case e.message != "" && e.cause != nil:
		return fmt.Sprintf("%s: %v", e.message, e.cause)
	case e.message != "":
		return e.message
	case e.cause != nil:
		return e.cause.Error()
	default:
		return fmt.Sprintf("claim failure (kind=%d)", e.kind)
	}
}

func (e *claimFailure) Unwrap() error { return e.cause }

// asClaimFailure unwraps a claimFailure from err if present. It returns the
// claimFailure and true, or (nil, false) if err does not carry one.
func asClaimFailure(err error) (*claimFailure, bool) {
	var f *claimFailure
	if errors.As(err, &f) {
		return f, true
	}
	return nil, false
}

// newDeniedFailure constructs a claimFailure for an actual quota denial.
func newDeniedFailure(reason, message string) *claimFailure {
	return &claimFailure{kind: claimFailureDenied, reason: reason, message: message}
}

// newTimeoutFailure constructs a claimFailure for an admission watch timeout.
func newTimeoutFailure(cause error) *claimFailure {
	return &claimFailure{kind: claimFailureTimeout, cause: cause}
}

// newConflictFailure constructs a claimFailure for a claim name that another
// evaluation holds.
func newConflictFailure(message string, cause error) *claimFailure {
	return &claimFailure{kind: claimFailureConflict, message: message, cause: cause}
}

// newChangedFailure constructs a claimFailure for a claim that changed
// between the plugin's read and its write.
func newChangedFailure(cause error) *claimFailure {
	return &claimFailure{kind: claimFailureChanged, cause: cause}
}

// newInternalFailure constructs a claimFailure for infrastructure errors
// (template render, claim wait, dynamic client, etc).
func newInternalFailure(cause error) *claimFailure {
	return &claimFailure{kind: claimFailureInternal, cause: cause}
}

// newMisconfiguredFailure constructs a claimFailure for a ClaimCreationPolicy
// that cannot enforce quota as written. cause carries the operator-facing
// detail (policy name, offending field) for logs and traces.
func newMisconfiguredFailure(reason string, cause error) *claimFailure {
	return &claimFailure{kind: claimFailureMisconfigured, reason: reason, cause: cause}
}

// renderFailure classifies an error from rendering a policy's claim template.
// A request condition that cannot be evaluated is a policy defect, not a
// transient fault.
func renderFailure(err error) *claimFailure {
	var condErr *engine.RequestConditionError
	if errors.As(err, &condErr) {
		return newMisconfiguredFailure("RequestConditionEvaluationFailed", err)
	}
	return newInternalFailure(fmt.Errorf("failed to render claim template: %w", err))
}

// tooManyRequests returns the 429 err carries, such as read-only storage's
// refusal of a claim write.
func tooManyRequests(err error) (*apierrors.StatusError, bool) {
	var status *apierrors.StatusError
	if errors.As(err, &status) && apierrors.IsTooManyRequests(status) {
		return status, true
	}
	return nil, false
}
