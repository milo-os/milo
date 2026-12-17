package cockroach

import (
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

// Two databases on one cluster have different identities, which stay put.
func TestDatabaseIdentity(t *testing.T) {
	b := testBackend(t)
	ctx := t.Context()
	id, err := b.Identity(ctx)
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(id, "cockroachdb:"), id)

	dsn, drop, err := createDatabase(ctx, baseDSN, "identity_other")
	require.NoError(t, err)
	t.Cleanup(drop)
	require.NoError(t, Migrate(ctx, dsn))
	other, err := DatabaseIdentity(ctx, dsn)
	require.NoError(t, err)
	require.NotEqual(t, id, other)
	again, err := DatabaseIdentity(ctx, dsn)
	require.NoError(t, err)
	require.Equal(t, other, again)
}

// An import records the etcd it came from, a reset forgets it, and an
// operation that changes data refuses a database of another identity.
func TestImportRecordsItsEtcdAndChecksTheDatabase(t *testing.T) {
	ctx := t.Context()
	dsn := migratedDatabase(t, "milo_identity_import_test")
	id, err := DatabaseIdentity(ctx, dsn)
	require.NoError(t, err)
	objects := []Object{{Project: "p", Key: "/pods/ns/a", Revision: 5, Value: []byte("v")}}

	other := Database{DSN: dsn, ID: "cockroachdb:other"}
	require.ErrorContains(t, ImportFromEtcd(ctx, other, EtcdCopy{Revision: 10, Floor: 100}, seqOf(objects)), "not cockroachdb:other")
	require.NoError(t, ImportFromEtcd(ctx, Database{DSN: dsn, ID: id}, EtcdCopy{Revision: 10, Floor: 100, Etcd: "etcd:00000000000000aa/datum-core/"}, seqOf(objects)))
	from, err := ImportedFrom(ctx, Database{DSN: dsn})
	require.NoError(t, err)
	require.Equal(t, "etcd:00000000000000aa/datum-core/", from)
	require.Equal(t, []int64{100}, oldFloors(t, dsn), "binaries from before read the floor")

	for _, err := range ReadObjects(ctx, other) {
		require.ErrorContains(t, err, "not cockroachdb:other", "reads check the database too")
		break
	}
	require.ErrorContains(t, ResetImport(ctx, other, ""), "not cockroachdb:other")
	require.ErrorIs(t, ResetImport(ctx, other, ""), ErrRefused, "another database takes an operator")
	_, err = EmptyDatabase(ctx, other)
	require.ErrorContains(t, err, "not cockroachdb:other")
	require.NoError(t, ResetImport(ctx, Database{DSN: dsn, ID: id}, ""))
	from, err = ImportedFrom(ctx, Database{DSN: dsn})
	require.NoError(t, err)
	require.Empty(t, from)
	require.Empty(t, oldFloors(t, dsn))

	// A move back's Finish that restarts empties the database again, and
	// finds it the same one.
	for range 2 {
		_, err = EmptyDatabase(ctx, Database{DSN: dsn, ID: id})
		require.NoError(t, err)
	}
	again, err := DatabaseIdentity(ctx, dsn)
	require.NoError(t, err)
	require.Equal(t, id, again)
}

// A reset removes only the import of the storage migration that asks, or an
// operator's when an operator asks.
func TestResetRemovesOnlyItsOwnImport(t *testing.T) {
	ctx := t.Context()
	dsn := migratedDatabase(t, "milo_reset_owner_test")
	db := Database{DSN: dsn}
	objects := []Object{{Project: "p", Key: "/pods/ns/a", Revision: 5, Value: []byte("v")}}
	require.NoError(t, ResetImport(ctx, db, "b"), "nothing to remove")

	require.NoError(t, ImportFromEtcd(ctx, db, EtcdCopy{Revision: 10, Floor: 100, By: "a"}, seqOf(objects)))
	require.ErrorContains(t, ResetImport(ctx, db, "b"), "storage migration a's import")
	require.ErrorIs(t, ResetImport(ctx, db, "b"), ErrRefused)
	require.ErrorContains(t, ResetImport(ctx, db, ""), "storage migration a's import")
	require.NoError(t, ResetImport(ctx, db, "a"))

	require.NoError(t, ImportFromEtcd(ctx, db, EtcdCopy{Revision: 10, Floor: 100}, seqOf(objects)))
	require.ErrorContains(t, ResetImport(ctx, db, "b"), "no storage migration imported")
	require.NoError(t, ResetImport(ctx, db, ""))

	require.NoError(t, ImportFromEtcd(ctx, db, EtcdCopy{Revision: 10, Floor: 100, By: "a"}, seqOf(nil)))
	require.ErrorContains(t, ResetImport(ctx, db, "b"), "storage migration a's import", "an import of nothing")
	require.NoError(t, ResetImport(ctx, db, "a"))
}

// An import, and its Preflight, refuse a database another's import stopped
// partway in, and a storage migration's an operator's.
func TestImportRefusesAnotherImportStoppedPartway(t *testing.T) {
	ctx := t.Context()
	dsn := migratedDatabase(t, "milo_import_partway_test")
	db := Database{DSN: dsn}
	objects := []Object{{Project: "p", Key: "/pods/ns/a", Revision: 5, Value: []byte("v")}}
	stopPartway := func() {
		exec(t, dsn, `UPDATE storage_migration SET revision_before_first_write = NULL, frozen_revision = NULL`)
		exec(t, dsn, `DELETE FROM etcd_import_revision_floor WHERE true`)
	}

	require.NoError(t, ImportFromEtcd(ctx, db, EtcdCopy{Revision: 10, Floor: 100, By: "a"}, seqOf(objects)))
	stopPartway()
	require.ErrorContains(t, CheckImportTarget(ctx, db, "b"), "storage migration a's import")
	require.ErrorContains(t, ImportFromEtcd(ctx, db, EtcdCopy{Revision: 10, Floor: 100, By: "b"}, seqOf(objects)), "storage migration a's import")
	require.NoError(t, CheckImportTarget(ctx, db, "a"), "its own import carries on")
	require.NoError(t, ResetImport(ctx, db, "a"))

	require.NoError(t, ImportFromEtcd(ctx, db, EtcdCopy{Revision: 10, Floor: 100}, seqOf(objects)))
	stopPartway()
	require.ErrorContains(t, CheckImportTarget(ctx, db, "b"), "no storage migration imported")
	require.NoError(t, CheckImportTarget(ctx, db, ""), "an operator's import carries on")
}

// exec runs sql in the database at dsn.
func exec(t *testing.T, dsn, sql string) {
	t.Helper()
	conn, err := pgx.Connect(t.Context(), dsn)
	require.NoError(t, err)
	defer conn.Close(t.Context())
	_, err = conn.Exec(t.Context(), sql)
	require.NoError(t, err)
}

// oldFloors returns the floors in the table binaries from before read.
func oldFloors(t *testing.T, dsn string) []int64 {
	t.Helper()
	conn, err := pgx.Connect(t.Context(), dsn)
	require.NoError(t, err)
	defer conn.Close(t.Context())
	rows, _ := conn.Query(t.Context(), `SELECT revision_before_first_write FROM etcd_import_revision_floor`)
	floors, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	require.NoError(t, err)
	return floors
}
