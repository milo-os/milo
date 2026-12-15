// Package agreements holds the rules about document revisions that both the
// agreements webhooks and controllers apply.
package agreements

import (
	"fmt"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/version"

	agreementsv1alpha1 "go.miloapis.com/milo/pkg/apis/agreements/v1alpha1"
)

// ParseVersion parses a DocumentVersion such as v2.0.0.
func ParseVersion(v agreementsv1alpha1.DocumentVersion) (*version.Version, error) {
	s := string(v)
	if !strings.HasPrefix(s, "v") {
		return nil, fmt.Errorf("version %q must start with v", s)
	}
	parsed, err := version.ParseSemantic(strings.TrimPrefix(s, "v"))
	if err != nil {
		return nil, fmt.Errorf("version %q isn't a semantic version: %w", s, err)
	}
	return parsed, nil
}

// CompareVersions returns -1, 0, or 1 as a is lower than, equal to, or
// higher than b.
func CompareVersions(a, b agreementsv1alpha1.DocumentVersion) (int, error) {
	pa, err := ParseVersion(a)
	if err != nil {
		return 0, err
	}
	pb, err := ParseVersion(b)
	if err != nil {
		return 0, err
	}
	return pa.Compare(pb.String())
}

// HighestRevision returns the revision with the highest version, or nil when
// revisions is empty.
//
// The name rule makes two revisions of one version impossible to store. If
// it still finds two, from data written before that rule, it refuses to pick
// and returns an error naming both, because neither can be shown to users as
// the text they accept. Callers fail closed on that error.
func HighestRevision(revisions []agreementsv1alpha1.DocumentRevision) (*agreementsv1alpha1.DocumentRevision, error) {
	var highest, tied *agreementsv1alpha1.DocumentRevision
	for i := range revisions {
		r := &revisions[i]
		if highest == nil {
			highest = r
			continue
		}
		cmp, err := CompareVersions(r.Spec.Version, highest.Spec.Version)
		if err != nil {
			return nil, err
		}
		switch {
		case cmp > 0:
			highest, tied = r, nil
		case cmp == 0:
			tied = r
		}
	}
	if tied != nil {
		return nil, fmt.Errorf("revisions %q and %q both have version %s, so neither is unambiguously the highest",
			highest.Name, tied.Name, highest.Spec.Version)
	}
	return highest, nil
}

// CurrentRevision returns the revision in effect at now: the highest version
// whose effectiveDate has passed. It returns nil when no revision has taken
// effect yet.
func CurrentRevision(revisions []agreementsv1alpha1.DocumentRevision, now time.Time) (*agreementsv1alpha1.DocumentRevision, error) {
	var effective []agreementsv1alpha1.DocumentRevision
	for _, r := range revisions {
		if !r.Spec.EffectiveDate.After(now) {
			effective = append(effective, r)
		}
	}
	return HighestRevision(effective)
}
