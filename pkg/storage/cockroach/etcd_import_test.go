package cockroach

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"iter"
	"slices"
	"testing"
	"time"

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
	dsn := migratedDatabase(t, "milo_import_test")

	const rev, floor = 500, 1000
	imported := []Object{
		{Key: "/pods/test-ns/s", Revision: 50, Value: storedPod(t, "/datum-core/pods/test-ns/s", "s")},
		{Project: "copied", Key: "/pods/test-ns/a", Revision: 100, Value: storedPod(t, "/projects/copied/pods/test-ns/a", "a")},
		{Project: "copied", Key: "/pods/test-ns/b", Revision: 205, Value: storedPod(t, "/projects/copied/pods/test-ns/b", "b")},
	}
	require.NoError(t, CheckImportTarget(ctx, Database{DSN: dsn}, ""))
	require.NoError(t, ImportFromEtcd(ctx, Database{DSN: dsn}, EtcdCopy{Revision: rev, Floor: floor, Frozen: false}, seqOf(imported)))
	require.ErrorContains(t, ImportFromEtcd(ctx, Database{DSN: dsn}, EtcdCopy{Revision: rev, Floor: floor, Frozen: true}, seqOf(imported)), "already finished")
	require.ErrorContains(t, CheckImportTarget(ctx, Database{DSN: dsn}, ""), "already finished")
	require.NoError(t, ResetImport(ctx, Database{DSN: dsn}, ""))
	require.NoError(t, CheckImportTarget(ctx, Database{DSN: dsn}, ""), "a reset import leaves the database as before")
	require.NoError(t, ImportFromEtcd(ctx, Database{DSN: dsn}, EtcdCopy{Revision: rev, Floor: floor, Frozen: true}, seqOf(imported)))
	require.Equal(t, imported, readAll(t, ReadObjects(ctx, Database{DSN: dsn})))
	highest, err := HighestRevision(ctx, Database{DSN: dsn})
	require.NoError(t, err)
	require.Equal(t, int64(floor), highest, "with no writes, every project is at the floor")

	b, err := Open(ctx, dsn, testOptions())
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
	highest, err = HighestRevision(ctx, Database{DSN: dsn})
	require.NoError(t, err)
	require.Equal(t, int64(floor+1), highest)
	require.ErrorContains(t, ResetImport(ctx, Database{DSN: dsn}, ""), "have written")
	b.Close()
	removed, err := EmptyDatabase(ctx, Database{DSN: dsn})
	require.NoError(t, err)
	require.Equal(t, int64(3), removed, "s, b and c are left; a was deleted")
	require.NoError(t, CheckImportTarget(ctx, Database{DSN: dsn}, ""), "an emptied database takes an import again")
	expiring, err := ExpiringObjects(ctx, Database{DSN: dsn})
	require.NoError(t, err)
	require.Zero(t, expiring)
}

// A project whose objects add up to more than CockroachDB takes in one
// statement imports in several.
func TestImportFromEtcdSplitsALargeProject(t *testing.T) {
	ctx := t.Context()
	dsn := migratedDatabase(t, "milo_import_large_test")

	// 200 objects of 100 KiB, 20 MiB in all, are fewer than one batch's
	// count and more than CockroachDB's 16 MiB statement limit.
	objects := make([]Object, 200)
	for i := range objects {
		objects[i] = Object{Project: "dns", Key: fmt.Sprintf("/dnsrecordsets/ns/r%03d", i), Revision: int64(i + 1), Value: bytes.Repeat([]byte{byte(i)}, 100<<10)}
	}
	require.NoError(t, ImportFromEtcd(ctx, Database{DSN: dsn}, EtcdCopy{Revision: 500, Floor: 1000, Frozen: false}, seqOf(objects)))
	require.Equal(t, objects, readAll(t, ReadObjects(ctx, Database{DSN: dsn})))

	for i := range objects {
		objects[i].Value = nil
	}
	require.Equal(t, objects, readAll(t, ReadKeys(ctx, Database{DSN: dsn})), "keys and revisions, without values")
}

// Many projects, each split over batches, import whole while the batches
// land out of order; a read that fails partway leaves no floor, so the import
// runs again.
func TestImportFromEtcdManyBatches(t *testing.T) {
	ctx := t.Context()
	dsn := migratedDatabase(t, "milo_import_many_test")

	var objects []Object
	for p := range 3 * importWriters {
		for i := range importBatch + 10 {
			objects = append(objects, Object{Project: fmt.Sprintf("p%02d", p), Key: fmt.Sprintf("/configmaps/ns/c%04d", i),
				Revision: int64(len(objects) + 1), Value: []byte{byte(i)}})
		}
	}
	rev := int64(len(objects))

	failing := func(yield func(Object, error) bool) {
		for i, o := range objects {
			if i == len(objects)/2 {
				yield(Object{}, errors.New("etcd went away"))
				return
			}
			if !yield(o, nil) {
				return
			}
		}
	}
	require.ErrorContains(t, ImportFromEtcd(ctx, Database{DSN: dsn}, EtcdCopy{Revision: rev, Floor: rev + 1000, Frozen: true}, failing), "etcd went away")
	_, imported, err := ImportedRevisionFloor(ctx, Database{DSN: dsn})
	require.NoError(t, err)
	require.False(t, imported, "a failed import sets no floor")

	require.NoError(t, ImportFromEtcd(ctx, Database{DSN: dsn}, EtcdCopy{Revision: rev, Floor: rev + 1000, Frozen: true}, seqOf(objects)))
	require.Equal(t, objects, readAll(t, ReadObjects(ctx, Database{DSN: dsn})))
}

// An import that API servers wrote only Leases to resets, since a move hands
// leader election to its destination before it can still abort.
func TestResetImportAfterLeaseWrites(t *testing.T) {
	ctx := t.Context()
	dsn := migratedDatabase(t, "milo_import_reset_test")
	require.NoError(t, ImportFromEtcd(ctx, Database{DSN: dsn}, EtcdCopy{Revision: 500, Floor: 1000, Frozen: false}, seqOf([]Object{
		{Key: "/pods/test-ns/s", Revision: 50, Value: storedPod(t, "/datum-core/pods/test-ns/s", "s")},
	})))

	b, err := Open(ctx, dsn, testOptions())
	require.NoError(t, err)
	t.Cleanup(b.Close)
	require.NoError(t, b.hub.waitReady(ctx))
	leases := testConfig("")
	leases.ResourcePrefix = "/leases/"
	lease := &example.Pod{ObjectMeta: metav1.ObjectMeta{Name: "l", Namespace: "test-ns"}}
	require.NoError(t, newTestStore(t, b, leases).Create(ctx, "/leases/test-ns/l", lease, &example.Pod{}, 0))
	b.Close()

	require.NoError(t, ResetImport(ctx, Database{DSN: dsn}, ""))
	require.NoError(t, CheckImportTarget(ctx, Database{DSN: dsn}, ""))
}

// WriteObjects writes as API servers do, above the floor, so watches see its
// changes, and a delete of a key with no live object changes nothing.
func TestWriteObjects(t *testing.T) {
	ctx := t.Context()
	dsn := migratedDatabase(t, "milo_write_objects_test")
	const rev, floor = 500, 1000
	stored := func(name string) []byte {
		data, err := runtime.Encode(testCodec(), &example.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns"}})
		require.NoError(t, err)
		return append([]byte("test!"), data...)
	}
	require.NoError(t, ImportFromEtcd(ctx, Database{DSN: dsn}, EtcdCopy{Revision: rev, Floor: floor, Frozen: false}, seqOf([]Object{
		{Key: "/leases/ns/gone", Revision: 40, Value: stored("gone")},
		{Key: "/leases/ns/l", Revision: 50, Value: stored("l")},
		{Key: "/pods/ns/p", Revision: 60, Value: stored("p")},
	})))

	b, err := Open(ctx, dsn, testOptions())
	require.NoError(t, err)
	t.Cleanup(b.Close)
	require.NoError(t, b.hub.waitReady(ctx))
	leases := testConfig("")
	leases.ResourcePrefix = "/leases/"
	w, err := newTestStore(t, b, leases).Watch(ctx, "/leases/", storage.ListOptions{ResourceVersion: fmt.Sprint(floor), Predicate: storage.Everything, Recursive: true})
	require.NoError(t, err)
	t.Cleanup(w.Stop)

	require.NoError(t, WriteObjects(ctx, Database{DSN: dsn}, "", []Object{{Key: "/leases/ns/l", Value: stored("l")}}, []string{"/leases/ns/gone", "/leases/ns/never"}))
	modified := nextEvent(t, w)
	require.Equal(t, watch.Modified, modified.Type)
	require.Equal(t, fmt.Sprint(floor+1), modified.Object.(*example.Pod).ResourceVersion)
	deleted := nextEvent(t, w)
	require.Equal(t, watch.Deleted, deleted.Type)
	require.Equal(t, "gone", deleted.Object.(*example.Pod).Name)

	require.Equal(t, []Object{{Key: "/leases/ns/l", Revision: floor + 1, Value: stored("l")}}, readAll(t, ReadLeases(ctx, Database{DSN: dsn})))
	highest, err := HighestRevision(ctx, Database{DSN: dsn})
	require.NoError(t, err)
	require.Equal(t, int64(floor+2), highest)
}

// WriteObjects writes more than one CockroachDB statement takes in several
// transactions, each change still at the project's next revision.
func TestWriteObjectsSplitsLargeWrites(t *testing.T) {
	ctx := t.Context()
	dsn := migratedDatabase(t, "milo_write_objects_large_test")
	const floor = 1000
	require.NoError(t, ImportFromEtcd(ctx, Database{DSN: dsn}, EtcdCopy{Revision: 500, Floor: floor, Frozen: false}, seqOf(nil)))
	var puts []Object
	for i := range 100 {
		puts = append(puts, Object{Key: fmt.Sprintf("/leases/ns/l%03d", i), Value: bytes.Repeat([]byte("v"), 180<<10)})
	}
	require.NoError(t, WriteObjects(ctx, Database{DSN: dsn}, "p", puts, nil))
	written := readAll(t, ReadLeases(ctx, Database{DSN: dsn}))
	require.Len(t, written, 100)
	for i, o := range written {
		require.Equal(t, int64(floor+1+i), o.Revision, o.Key)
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
func migratedDatabase(t *testing.T, name string) string {
	t.Helper()
	ctx := t.Context()
	testBackend(t)
	dsn, drop, err := createDatabase(ctx, baseDSN, fmt.Sprintf("%s_%d", name, time.Now().UnixNano()))
	require.NoError(t, err)
	t.Cleanup(drop)
	require.NoError(t, Migrate(ctx, dsn))
	return dsn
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
	licensed, known, err := Licensed(t.Context(), migratedDatabase(t, "license"))
	require.NoError(t, err)
	require.True(t, known)
	require.False(t, licensed)
}
