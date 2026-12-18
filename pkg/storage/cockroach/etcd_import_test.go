package cockroach

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/apiserver/pkg/apis/example"
	"k8s.io/apiserver/pkg/storage"
	"k8s.io/apiserver/pkg/storage/value"
)

// Imported objects keep their etcd revisions, and every project, imported or
// new, continues from the floor. Revisions below the floor are gone, and the
// feed, which replays the import, still releases the first write after it.
func TestImportFromEtcd(t *testing.T) {
	ctx := t.Context()
	db := migratedDatabase(t, "milo_import_test")

	const rev, floor = 500, 1000
	imported := []Object{
		{Key: "/pods/test-ns/s", Revision: 50, Value: storedPod(t, "/datum-core/pods/test-ns/s", "s")},
		{Project: "copied", Key: "/pods/test-ns/a", Revision: 100, Value: storedPod(t, "/projects/copied/pods/test-ns/a", "a")},
		{Project: "copied", Key: "/pods/test-ns/b", Revision: 205, Value: storedPod(t, "/projects/copied/pods/test-ns/b", "b")},
	}
	require.NoError(t, CheckImportTarget(ctx, db, ""))
	require.NoError(t, ImportFromEtcd(ctx, db, EtcdCopy{Revision: rev, Floor: floor, Frozen: false}, seqOf(imported)))
	require.ErrorContains(t, ImportFromEtcd(ctx, db, EtcdCopy{Revision: rev, Floor: floor, Frozen: true}, seqOf(imported)), "already finished")
	require.ErrorContains(t, CheckImportTarget(ctx, db, ""), "already finished")
	require.NoError(t, ResetImport(ctx, db, ""))
	require.NoError(t, CheckImportTarget(ctx, db, ""), "a reset import leaves the database as before")
	require.NoError(t, ImportFromEtcd(ctx, db, EtcdCopy{Revision: rev, Floor: floor, Frozen: true}, seqOf(imported)))
	require.Equal(t, imported, readAll(t, ReadObjects(ctx, db)))
	highest, err := HighestRevision(ctx, db, nil)
	require.NoError(t, err)
	require.Equal(t, int64(floor), highest, "with no writes, every project is at the floor")

	b, err := Open(ctx, db.DSN, testOptions())
	require.NoError(t, err)
	t.Cleanup(b.Close)
	require.NoError(t, b.hub.waitReady(ctx))
	require.Equal(t, int64(rev), b.hub.frozen, "an import after writes stopped continues watches from its revision")
	copied := newTestStore(t, b, keyBound(testConfig("copied"), "/projects/copied"))
	shared := newTestStore(t, b, keyBound(testConfig(""), "/datum-core"))
	fresh := newTestStore(t, b, testConfig("fresh"))

	got := &example.Pod{}
	require.NoError(t, copied.Get(ctx, "/pods/test-ns/a", storage.GetOptions{}, got))
	require.Equal(t, "100", got.ResourceVersion)
	require.NoError(t, shared.Get(ctx, "/pods/test-ns/s", storage.GetOptions{}, got))
	require.Equal(t, "50", got.ResourceVersion)
	for _, s := range []testStore{copied, fresh} {
		current, err := s.GetCurrentResourceVersion(ctx)
		require.NoError(t, err)
		require.Equal(t, uint64(floor), current)
	}

	gone := nextEvent(t, watchFrom(ctx, t, copied, "205"))
	require.Equal(t, watch.Error, gone.Type)
	require.True(t, apierrors.IsResourceExpired(apierrors.FromObject(gone.Object)), "%v", gone.Object)
	err = copied.GetList(ctx, "/pods/", storage.ListOptions{
		ResourceVersion: "205", ResourceVersionMatch: metav1.ResourceVersionMatchExact, Predicate: storage.Everything, Recursive: true,
	}, &example.PodList{})
	require.True(t, apierrors.IsResourceExpired(err), "%v", err)

	w := watchFrom(ctx, t, copied, fmt.Sprint(floor))
	rv := "100"
	require.NoError(t, copied.Delete(ctx, "/pods/test-ns/a", &example.Pod{}, &storage.Preconditions{ResourceVersion: &rv}, storage.ValidateAllObjectFunc, nil, storage.DeleteOptions{}))
	require.Equal(t, fmt.Sprint(floor+1), requireDeleted(t, w, "a", rv))
	require.Equal(t, fmt.Sprint(floor+1), createPod(ctx, t, fresh, "c").ResourceVersion)
	highest, err = HighestRevision(ctx, db, nil)
	require.NoError(t, err)
	require.Equal(t, int64(floor+1), highest)
	require.ErrorContains(t, ResetImport(ctx, db, ""), "have written")
	b.Close()
	removed, err := EmptyDatabase(ctx, db)
	require.NoError(t, err)
	require.Equal(t, int64(3), removed, "s, b and c are left; a was deleted")
	require.NoError(t, CheckImportTarget(ctx, db, ""), "an emptied database takes an import again")
	expiring, err := ExpiringObjects(ctx, db)
	require.NoError(t, err)
	require.Zero(t, expiring)
}

// An import splits a project into batches by count and by bytes, and many
// projects' batches land out of order. A read that fails partway leaves no
// floor, so the import runs again.
func TestImportFromEtcdInBatches(t *testing.T) {
	ctx := t.Context()
	db := migratedDatabase(t, "milo_import_batches_test")

	var objects []Object
	add := func(project, key string, value []byte) {
		objects = append(objects, Object{Project: project, Key: key, Revision: int64(len(objects) + 1), Value: value})
	}
	// 200 objects of 100 KiB, 20 MiB in all, are fewer than one batch's count
	// and more than CockroachDB's 16 MiB statement limit.
	for i := range 200 {
		add("dns", fmt.Sprintf("/dnsrecordsets/ns/r%03d", i), bytes.Repeat([]byte{byte(i)}, 100<<10))
	}
	for p := range 3 * importWriters {
		for i := range importBatch + 10 {
			add(fmt.Sprintf("p%02d", p), fmt.Sprintf("/configmaps/ns/c%04d", i), []byte{byte(i)})
		}
	}
	copied := EtcdCopy{Revision: int64(len(objects)), Floor: int64(len(objects)) + 1000, Frozen: true}

	failing := func(yield func(Object, error) bool) {
		for _, o := range objects[:len(objects)/2] {
			if !yield(o, nil) {
				return
			}
		}
		yield(Object{}, errors.New("etcd went away"))
	}
	require.ErrorContains(t, ImportFromEtcd(ctx, db, copied, failing), "etcd went away")
	_, imported, err := ImportedRevisionFloor(ctx, db)
	require.NoError(t, err)
	require.False(t, imported, "a failed import sets no floor")

	require.NoError(t, ImportFromEtcd(ctx, db, copied, seqOf(objects)))
	require.Equal(t, objects, readAll(t, ReadObjects(ctx, db)))
	for i := range objects {
		objects[i].Value = nil
	}
	require.Equal(t, objects, readAll(t, ReadKeys(ctx, db)), "keys and revisions, without values")
}

// WriteObjects writes as API servers do, above the floor, so watches see its
// changes, and a delete of a key with no live object changes nothing. It
// writes more than one statement takes in several transactions, each change
// still at the project's next revision. Given projects, ReadLeases reads only
// their live Leases and HighestRevision only their heads, each through the
// primary key's spans rather than a scan of the table.
func TestWriteObjects(t *testing.T) {
	ctx := t.Context()
	db := migratedDatabase(t, "milo_write_objects_test")
	const floor = 1000
	require.NoError(t, ImportFromEtcd(ctx, db, EtcdCopy{Revision: 500, Floor: floor}, seqOf([]Object{
		{Key: "/leases/test-ns/gone", Revision: 40, Value: storedPod(t, "test!", "gone")},
		{Key: "/leases/test-ns/l", Revision: 50, Value: storedPod(t, "test!", "l")},
		{Key: "/pods/test-ns/p", Revision: 60, Value: storedPod(t, "test!", "p")},
	})))

	b, err := Open(ctx, db.DSN, testOptions())
	require.NoError(t, err)
	t.Cleanup(b.Close)
	require.NoError(t, b.hub.waitReady(ctx))
	leases := testConfig("")
	leases.ResourcePrefix = "/leases/"
	w, err := newTestStore(t, b, leases).Watch(ctx, "/leases/", storage.ListOptions{ResourceVersion: fmt.Sprint(floor), Predicate: storage.Everything, Recursive: true})
	require.NoError(t, err)
	t.Cleanup(w.Stop)
	require.NoError(t, WriteObjects(ctx, db, "", []Object{{Key: "/leases/test-ns/l", Value: storedPod(t, "test!", "l")}},
		[]string{"/leases/test-ns/gone", "/leases/test-ns/never"}))
	modified := nextEvent(t, w)
	require.Equal(t, watch.Modified, modified.Type)
	require.Equal(t, fmt.Sprint(floor+1), modified.Object.(*example.Pod).ResourceVersion)
	deleted := nextEvent(t, w)
	require.Equal(t, watch.Deleted, deleted.Type)
	require.Equal(t, "gone", deleted.Object.(*example.Pod).Name)

	require.NoError(t, WriteObjects(ctx, db, "p1", []Object{{Key: "/leases/ns/b", Value: []byte("b")}, {Key: "/leases/ns/gone", Value: []byte("g")}}, nil))
	require.NoError(t, WriteObjects(ctx, db, "p1", nil, []string{"/leases/ns/gone"}))
	require.NoError(t, WriteObjects(ctx, db, "p2", []Object{{Key: "/leases0", Value: []byte("not a Lease")}, {Key: "/leasesx/y", Value: []byte("nor this")}}, nil))
	for range 5 {
		require.NoError(t, WriteObjects(ctx, db, "p3", []Object{{Key: "/leases/ns/c", Value: []byte("c")}}, nil))
	}
	projects, err := Projects(ctx, db)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"", "p1", "p2", "p3"}, projects)
	leaseRevisions := func(projects []string) []string {
		var keys []string
		for _, o := range readAll(t, ReadLeases(ctx, db, projects)) {
			keys = append(keys, fmt.Sprintf("%s%s@%d", o.Project, o.Key, o.Revision))
		}
		return keys
	}
	all := []string{"/leases/test-ns/l@1001", "p1/leases/ns/b@1001", "p3/leases/ns/c@1005"}
	require.Equal(t, all, leaseRevisions(projects))
	require.Equal(t, all, leaseRevisions(nil))
	require.Equal(t, []string{"p1/leases/ns/b@1001"}, leaseRevisions([]string{"p1", "p2"}))
	for _, c := range []struct {
		projects []string
		want     int64
	}{{nil, 1005}, {projects, 1005}, {[]string{"", "p1"}, 1003}, {[]string{"p9"}, 1000}} {
		highest, err := HighestRevision(ctx, db, c.projects)
		require.NoError(t, err)
		require.Equal(t, c.want, highest, "projects %q", c.projects)
	}

	var puts []Object
	for i := range 100 {
		puts = append(puts, Object{Key: fmt.Sprintf("/leases/ns/l%03d", i), Value: bytes.Repeat([]byte("v"), 180<<10)})
	}
	require.NoError(t, WriteObjects(ctx, db, "large", puts, nil))
	written := readAll(t, ReadLeases(ctx, db, []string{"large"}))
	require.Len(t, written, len(puts))
	for i, o := range written {
		require.Equal(t, int64(floor+1+i), o.Revision, o.Key)
	}

	pool, err := pgxpool.New(ctx, db.DSN)
	require.NoError(t, err)
	defer pool.Close()
	for _, query := range []string{
		`SELECT project, key, rv, value FROM objects WHERE project = ANY($1) AND key >= '/leases/' AND key < '/leases0' AND NOT deleted ORDER BY project, key`,
		`SELECT COALESCE(max(rv), 0) FROM objects WHERE project = ANY($1) AND key = ''`,
	} {
		rows, _ := pool.Query(ctx, "EXPLAIN "+query, projects)
		plan, err := pgx.CollectRows(rows, pgx.RowTo[string])
		require.NoError(t, err)
		require.NotContains(t, strings.Join(plan, "\n"), "FULL SCAN", query)
	}
}

// storedPod is a pod's value as keyBoundTransformer stores it under etcdKey.
func storedPod(t *testing.T, etcdKey, name string) []byte {
	t.Helper()
	data, err := runtime.Encode(testCodec(), &example.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "test-ns"}})
	require.NoError(t, err)
	return append([]byte(etcdKey), data...)
}

// keyBound is c with the etcd prefix pathPrefix and a keyBoundTransformer.
func keyBound(c Config, pathPrefix string) Config {
	c.PathPrefix, c.Transformer = pathPrefix, keyBoundTransformer{}
	return c
}

// keyBoundTransformer reads a value only under the etcd key it was stored
// under, as encryption at rest authenticates it, so a copied value is readable
// only if the store derives the same etcd key.
type keyBoundTransformer struct{}

func (keyBoundTransformer) TransformFromStorage(_ context.Context, data []byte, c value.Context) ([]byte, bool, error) {
	rest, ok := bytes.CutPrefix(data, c.AuthenticatedData())
	if !ok {
		return nil, false, fmt.Errorf("the value was not stored under %q", c.AuthenticatedData())
	}
	return rest, false, nil
}

func (keyBoundTransformer) TransformToStorage(_ context.Context, data []byte, c value.Context) ([]byte, error) {
	return append(slices.Clone(c.AuthenticatedData()), data...), nil
}

func seqOf(objects []Object) iter.Seq2[Object, error] {
	return func(yield func(Object, error) bool) {
		for _, o := range objects {
			if !yield(o, nil) {
				return
			}
		}
	}
}

// migratedDatabase returns a new database, migrated and dropped at the end
// of the test, named after name.
func migratedDatabase(t *testing.T, name string) Database {
	t.Helper()
	ctx := t.Context()
	testBackend(t)
	dsn, drop, err := createDatabase(ctx, baseDSN, fmt.Sprintf("%s_%d", name, time.Now().UnixNano()))
	require.NoError(t, err)
	t.Cleanup(drop)
	require.NoError(t, Migrate(ctx, dsn))
	return Database{DSN: dsn}
}

// readAll collects objects, failing the test on an error.
func readAll(t *testing.T, objects iter.Seq2[Object, error]) []Object {
	t.Helper()
	var read []Object
	for o, err := range objects {
		require.NoError(t, err)
		read = append(read, o)
	}
	return read
}

// The test cluster runs without a license.
func TestLicensed(t *testing.T) {
	testBackend(t)
	licensed, known, err := Licensed(t.Context(), baseDSN)
	require.NoError(t, err)
	require.True(t, known)
	require.False(t, licensed)
}
