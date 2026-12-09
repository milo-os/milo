package agreements

import (
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	agreementsv1alpha1 "go.miloapis.com/milo/pkg/apis/agreements/v1alpha1"
)

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a, b agreementsv1alpha1.DocumentVersion
		want int
	}{
		{"v1.0.0", "v1.0.0", 0},
		{"v1.0.0", "v2.0.0", -1},
		{"v2.0.0", "v1.9.9", 1},
		// Numeric, not lexical: 10 is higher than 9.
		{"v1.10.0", "v1.9.0", 1},
		{"v1.0.10", "v1.0.9", 1},
	}
	for _, c := range cases {
		got, err := CompareVersions(c.a, c.b)
		if err != nil {
			t.Fatalf("CompareVersions(%s, %s): %v", c.a, c.b, err)
		}
		if got != c.want {
			t.Errorf("CompareVersions(%s, %s) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
	for _, bad := range []agreementsv1alpha1.DocumentVersion{"1.0.0", "v1.0", "vX"} {
		if _, err := ParseVersion(bad); err == nil {
			t.Errorf("ParseVersion(%q) succeeded, want an error", bad)
		}
	}
}

func rev(name string, v agreementsv1alpha1.DocumentVersion, effective time.Time) agreementsv1alpha1.DocumentRevision {
	r := agreementsv1alpha1.DocumentRevision{}
	r.Name = name
	r.Spec.Version = v
	r.Spec.EffectiveDate = metav1.NewTime(effective)
	return r
}

func TestCurrentRevision(t *testing.T) {
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	past := now.Add(-48 * time.Hour)
	revisions := []agreementsv1alpha1.DocumentRevision{
		rev("v1", "v1.0.0", past.Add(-time.Hour)),
		rev("v2", "v2.0.0", past),
		rev("v3", "v3.0.0", now.Add(time.Hour)), // scheduled
	}

	current, err := CurrentRevision(revisions, now)
	if err != nil {
		t.Fatal(err)
	}
	if current == nil || current.Name != "v2" {
		t.Errorf("current = %v, want v2", current)
	}

	// A revision whose effectiveDate is exactly now is in effect.
	atNow, err := CurrentRevision([]agreementsv1alpha1.DocumentRevision{rev("v1", "v1.0.0", now)}, now)
	if err != nil || atNow == nil {
		t.Errorf("revision effective at now isn't current: %v, %v", atNow, err)
	}

	none, err := CurrentRevision([]agreementsv1alpha1.DocumentRevision{rev("v3", "v3.0.0", now.Add(time.Hour))}, now)
	if err != nil || none != nil {
		t.Errorf("only a scheduled revision: current = %v, %v; want nil", none, err)
	}

	highest, err := HighestRevision(revisions)
	if err != nil || highest.Name != "v3" {
		t.Errorf("highest = %v, %v; want v3", highest, err)
	}
}

func TestHighestRevisionRefusesDuplicateVersions(t *testing.T) {
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)

	// Two revisions share the highest version: no answer.
	_, err := HighestRevision([]agreementsv1alpha1.DocumentRevision{
		rev("a", "v1.0.0", now), rev("b", "v2.0.0", now), rev("c", "v2.0.0", now),
	})
	if err == nil || !strings.Contains(err.Error(), `revisions "b" and "c" both have version v2.0.0`) {
		t.Errorf("err = %v, want a refusal naming b and c", err)
	}

	// A duplicate below the highest doesn't matter.
	highest, err := HighestRevision([]agreementsv1alpha1.DocumentRevision{
		rev("a", "v1.0.0", now), rev("b", "v1.0.0", now), rev("c", "v2.0.0", now),
	})
	if err != nil || highest.Name != "c" {
		t.Errorf("highest = %v, %v; want c", highest, err)
	}

	// A higher version after a tie clears it.
	highest, err = HighestRevision([]agreementsv1alpha1.DocumentRevision{
		rev("a", "v1.0.0", now), rev("b", "v1.0.0", now), rev("c", "v1.1.0", now),
	})
	if err != nil || highest.Name != "c" {
		t.Errorf("highest = %v, %v; want c", highest, err)
	}

	// CurrentRevision inherits the refusal.
	if _, err := CurrentRevision([]agreementsv1alpha1.DocumentRevision{rev("a", "v1.0.0", now), rev("b", "v1.0.0", now)}, now); err == nil {
		t.Error("CurrentRevision picked one of two equal versions")
	}
}
