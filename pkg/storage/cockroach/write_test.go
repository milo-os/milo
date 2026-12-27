package cockroach

import (
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/component-base/metrics/legacyregistry"
	"k8s.io/component-base/metrics/testutil"
)

func TestWriteBatchRejectsInvalidWrites(t *testing.T) {
	for name, writes := range map[string][]write{
		"empty":         nil,
		"counter key":   {createWrite("", nil, 0)},
		"duplicate key": {createWrite("a", nil, 0), createWrite("a", nil, 0)},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := newWriteBatch(writes...)
			require.Error(t, err)
		})
	}
	b, err := newWriteBatch(createWrite("b", nil, 0), createWrite("a", nil, 0))
	require.NoError(t, err)
	require.Equal(t, []string{"", "b", "a"}, b.keys, "the counter's key comes first, then the writes' in order")
}

// A precondition no row can meet fails its own write, not the batch.
func TestWriteMatches(t *testing.T) {
	live := &row{rev: 5}
	require.True(t, createWrite("a", nil, 0).matches(nil), "create of a missing key")
	require.False(t, deleteWrite("a", 5).matches(nil), "delete of a missing key")
	require.False(t, updateWrite("a", -1, nil, 0).matches(live))
	require.True(t, deleteWrite("a", 5).matches(live))
	require.False(t, createWrite("a", nil, 0).matches(live), "create of a live key")
}

// A collector reports nothing until it's noted a revision, then the highest
// one noted, which for a batch is its last.
func TestCommittedRevisionCoversWholeBatches(t *testing.T) {
	require.NoError(t, testutil.CustomCollectAndCompare(&revisionCollector{}, strings.NewReader(""), "cockroachstorage_committed_revision"))
	shared := testBackend(t)
	c := &revisionCollector{}
	b := &Backend{pool: shared.pool, floor: shared.floor, committed: c}
	project := fmt.Sprintf("test-%s-%d", t.Name(), time.Now().UnixNano())
	batch := func(keys ...string) []writeResult {
		var writes []write
		for _, k := range keys {
			writes = append(writes, createWrite(k, []byte(k), 0))
		}
		wb, err := newWriteBatch(writes...)
		require.NoError(t, err)
		results, err := b.tryCommitBatch(t.Context(), project, wb)
		require.NoError(t, err)
		return results
	}
	results := batch("/pods/ns/a", "/pods/ns/b", "/pods/ns/c")
	last := results[len(results)-1].rev
	require.Equal(t, results[0].rev+2, last)
	c.note(last - 1)
	require.NoError(t, testutil.CustomCollectAndCompare(c, strings.NewReader(`
		# HELP cockroachstorage_committed_revision [ALPHA] `+committedRevisionHelp+`
		# TYPE cockroachstorage_committed_revision gauge
		cockroachstorage_committed_revision `+strconv.FormatInt(last, 10)+`
	`), "cockroachstorage_committed_revision"))
}

// A backend reports its floor before any write, through the registered
// collector.
func TestCommittedRevisionStartsAtTheFloor(t *testing.T) {
	ctx := t.Context()
	db := migratedDatabase(t, "milo_committed_revision_test")
	const floor = 1 << 40 // above any other test's revisions
	require.NoError(t, ImportFromEtcd(ctx, db, EtcdCopy{Revision: 500, Floor: floor}, seqOf(nil)))
	b, err := Open(ctx, db.DSN, testOptions())
	require.NoError(t, err)
	t.Cleanup(b.Close)
	require.NoError(t, testutil.GatherAndCompare(legacyregistry.DefaultGatherer, strings.NewReader(`
		# HELP cockroachstorage_committed_revision [ALPHA] `+committedRevisionHelp+`
		# TYPE cockroachstorage_committed_revision gauge
		cockroachstorage_committed_revision `+strconv.FormatInt(floor, 10)+`
	`), "cockroachstorage_committed_revision"))
}
