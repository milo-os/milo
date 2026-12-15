package migration

import (
	"iter"
	"testing"

	"github.com/stretchr/testify/require"

	"go.miloapis.com/milo/pkg/storage/cockroach"
)

func objects(os ...cockroach.Object) iter.Seq2[cockroach.Object, error] {
	return func(yield func(cockroach.Object, error) bool) {
		for _, o := range os {
			if !yield(o, nil) {
				return
			}
		}
	}
}

func TestCompare(t *testing.T) {
	same := cockroach.Object{Key: "/a", Revision: 1, Value: []byte("a")}
	source := objects(
		same,
		cockroach.Object{Project: "p", Key: "/missing", Revision: 2, Value: []byte("m")},
		cockroach.Object{Project: "p", Key: "/moved", Revision: 3, Value: []byte("v")},
		cockroach.Object{Project: "p", Key: "/changed", Revision: 4, Value: []byte("v")},
	)
	copied := objects(
		cockroach.Object{Project: "p", Key: "/extra", Revision: 5, Value: []byte("e")},
		cockroach.Object{Project: "p", Key: "/moved", Revision: 6, Value: []byte("v")},
		cockroach.Object{Project: "p", Key: "/changed", Revision: 4, Value: []byte("w")},
		same,
	)
	n, diffs, err := Compare(source, copied)
	require.NoError(t, err)
	require.Equal(t, 4, n)
	require.Equal(t, []Difference{
		{Project: "p", Key: "/changed", Source: 4, Copy: 4},
		{Project: "p", Key: "/extra", Copy: 5},
		{Project: "p", Key: "/missing", Source: 2},
		{Project: "p", Key: "/moved", Source: 3, Copy: 6, SameValue: true},
	}, diffs)

	n, diffs, err = CompareValues(source, copied)
	require.NoError(t, err)
	require.Equal(t, 4, n)
	require.Equal(t, []Difference{
		{Project: "p", Key: "/changed", Source: 4, Copy: 4},
		{Project: "p", Key: "/extra", Copy: 5},
		{Project: "p", Key: "/missing", Source: 2},
	}, diffs, "a new revision alone is no difference")
}

// Leases differ between the sides as leader election renews them, so the
// compare leaves them out.
func TestCompareLeavesOutLeases(t *testing.T) {
	same := cockroach.Object{Key: "/pods/ns/a", Revision: 1, Value: []byte("a")}
	n, diffs, err := Compare(
		objects(same, cockroach.Object{Key: "/leases/ns/l", Revision: 2, Value: []byte("old")}),
		objects(same, cockroach.Object{Key: "/leases/ns/l", Revision: 9, Value: []byte("renewed")}, cockroach.Object{Project: "p", Key: "/leases/ns/new", Revision: 10}),
	)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.Empty(t, diffs)
}
