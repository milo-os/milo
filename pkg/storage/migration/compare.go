package migration

import (
	"cmp"
	"crypto/sha256"
	"fmt"
	"iter"
	"slices"
	"strings"

	"go.miloapis.com/milo/pkg/storage/cockroach"
)

// A Difference is an object that two copies don't hold alike.
type Difference struct {
	Project, Key string
	// Source and Copy are the object's revision in each copy, or 0 where
	// it's missing.
	Source, Copy int64
	// SameValue is true when both copies hold the object with the same value,
	// so only its revision differs.
	SameValue bool
}

func (d Difference) String() string {
	at := fmt.Sprintf("project %q key %q", d.Project, d.Key)
	switch {
	case d.Copy == 0:
		return fmt.Sprintf("%s: missing from the copy", at)
	case d.Source == 0:
		return fmt.Sprintf("%s: only in the copy, at revision %d", at, d.Copy)
	case d.SameValue:
		return fmt.Sprintf("%s: revision %d in the source, %d in the copy", at, d.Source, d.Copy)
	default:
		return fmt.Sprintf("%s: the value differs, at revision %d in the source and %d in the copy", at, d.Source, d.Copy)
	}
}

type objectID struct{ project, key string }

type version struct {
	rev   int64
	value [sha256.Size]byte
}

// Compare reads both copies and returns how many objects the source holds
// and every object the copy doesn't hold alike, with the same revision and
// value, by project and key. Neither copy has to be in any order, and the
// source is held in memory as a hash per object. Leases are left out, since
// leader election keeps writing them on whichever side takes Lease writes.
func Compare(source, copied iter.Seq2[cockroach.Object, error]) (int, []Difference, error) {
	return compare(source, copied, true, notLease)
}

// CompareValues is Compare for a copy whose objects have new revisions: an
// object differs only when it is missing, extra, or has another value.
func CompareValues(source, copied iter.Seq2[cockroach.Object, error]) (int, []Difference, error) {
	return compare(source, copied, false, notLease)
}

func notLease(key string) bool { return !isLease(key) }

// isLease reports whether key, as CockroachDB storage keys objects, is a
// coordination.k8s.io Lease.
func isLease(key string) bool { return strings.HasPrefix(key, "/leases/") }

// compare compares the objects whose keys keep holds for.
func compare(source, copied iter.Seq2[cockroach.Object, error], revisions bool, keep func(key string) bool) (int, []Difference, error) {
	want := map[objectID]version{}
	for o, err := range source {
		if err != nil {
			return 0, nil, fmt.Errorf("read the source: %w", err)
		}
		if !keep(o.Key) {
			continue
		}
		want[objectID{o.Project, o.Key}] = version{o.Revision, sha256.Sum256(o.Value)}
	}
	objects := len(want)
	var diffs []Difference
	for o, err := range copied {
		if err != nil {
			return 0, nil, fmt.Errorf("read the copy: %w", err)
		}
		if !keep(o.Key) {
			continue
		}
		id := objectID{o.Project, o.Key}
		w, ok := want[id]
		delete(want, id)
		sameValue := ok && w.value == sha256.Sum256(o.Value)
		if !sameValue || revisions && w.rev != o.Revision {
			diffs = append(diffs, Difference{Project: o.Project, Key: o.Key, Source: w.rev, Copy: o.Revision, SameValue: sameValue})
		}
	}
	for id, w := range want {
		diffs = append(diffs, Difference{Project: id.project, Key: id.key, Source: w.rev})
	}
	slices.SortFunc(diffs, func(a, b Difference) int {
		return cmp.Or(cmp.Compare(a.Project, b.Project), cmp.Compare(a.Key, b.Key))
	})
	return objects, diffs, nil
}

// values yields objects.
func values(objects []cockroach.Object) iter.Seq2[cockroach.Object, error] {
	return func(yield func(cockroach.Object, error) bool) {
		for _, o := range objects {
			if !yield(o, nil) {
				return
			}
		}
	}
}

// collect returns every object objects yields, or the first error.
func collect(objects iter.Seq2[cockroach.Object, error]) ([]cockroach.Object, error) {
	var out []cockroach.Object
	for o, err := range objects {
		if err != nil {
			return out, err
		}
		out = append(out, o)
	}
	return out, nil
}
