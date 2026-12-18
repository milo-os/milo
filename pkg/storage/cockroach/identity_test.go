package cockroach

import (
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

// Each database has an identity of its own, which stays put, and every
// operation on an import refuses a database of another identity. An import
// records the etcd it came from, and only the storage migration that imported,
// or an operator for an operator's import, may reset it or carry on with it
// once it stopped partway.
func TestImportIdentity(t *testing.T) {
	ctx := t.Context()
	shared, err := testBackend(t).Identity(ctx)
	require.NoError(t, err)
	db := migratedDatabase(t, "milo_import_identity_test")
	id, err := DatabaseIdentity(ctx, db.DSN)
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(id, "cockroachdb:"), id)
	require.NotEqual(t, shared, id)
	db.ID = id

	objects := []Object{{Project: "p", Key: "/pods/ns/a", Revision: 5, Value: []byte("v")}}
	importBy := func(by string, objects ...Object) error {
		return ImportFromEtcd(ctx, db, EtcdCopy{Revision: 10, Floor: 100, Etcd: "etcd:00000000000000aa/datum-core/", By: by}, seqOf(objects))
	}
	refused := func(err error, reason string) {
		t.Helper()
		require.ErrorIs(t, err, ErrRefused)
		require.ErrorContains(t, err, reason)
	}
	stopPartway := func() {
		exec(t, db.DSN, `UPDATE storage_migration SET revision_before_first_write = NULL, frozen_revision = NULL`)
		exec(t, db.DSN, `DELETE FROM etcd_import_revision_floor WHERE true`)
	}

	other := Database{DSN: db.DSN, ID: "cockroachdb:other"}
	refused(ImportFromEtcd(ctx, other, EtcdCopy{Revision: 10, Floor: 100}, seqOf(objects)), "not cockroachdb:other")
	refused(ResetImport(ctx, other, ""), "not cockroachdb:other")
	_, err = EmptyDatabase(ctx, other)
	refused(err, "not cockroachdb:other")
	for _, err := range ReadObjects(ctx, other) {
		refused(err, "not cockroachdb:other")
		break
	}

	require.NoError(t, ResetImport(ctx, db, "b"), "nothing to remove")
	require.NoError(t, importBy("a", objects...))
	from, err := ImportedFrom(ctx, db)
	require.NoError(t, err)
	require.Equal(t, "etcd:00000000000000aa/datum-core/", from)
	require.Equal(t, []int64{100}, oldFloors(t, db.DSN), "binaries from before read the floor")
	refused(ResetImport(ctx, db, "b"), "storage migration a's import")
	refused(ResetImport(ctx, db, ""), "storage migration a's import")
	require.NoError(t, WriteObjects(ctx, db, "p", []Object{{Key: "/leases/ns/l", Value: []byte("l")}}, nil))
	require.NoError(t, ResetImport(ctx, db, "a"), "servers write Leases once a move hands them leader election, before it can still abort")
	from, err = ImportedFrom(ctx, db)
	require.NoError(t, err)
	require.Empty(t, from)
	require.Empty(t, oldFloors(t, db.DSN))

	require.NoError(t, importBy("a"))
	refused(ResetImport(ctx, db, "b"), "storage migration a's import")
	require.NoError(t, ResetImport(ctx, db, "a"), "an import of nothing")

	require.NoError(t, importBy("a", objects...))
	stopPartway()
	refused(CheckImportTarget(ctx, db, "b"), "storage migration a's import")
	refused(importBy("b", objects...), "storage migration a's import")
	require.NoError(t, CheckImportTarget(ctx, db, "a"), "its own import carries on")
	require.NoError(t, ResetImport(ctx, db, "a"))

	require.NoError(t, importBy("", objects...))
	refused(ResetImport(ctx, db, "b"), "no storage migration imported")
	stopPartway()
	refused(CheckImportTarget(ctx, db, "b"), "no storage migration imported")
	require.NoError(t, CheckImportTarget(ctx, db, ""), "an operator's import carries on")
	require.NoError(t, ResetImport(ctx, db, ""))

	// A move back's Finish that restarts empties the database again, and
	// finds it the same one.
	for range 2 {
		_, err = EmptyDatabase(ctx, db)
		require.NoError(t, err)
	}
	again, err := DatabaseIdentity(ctx, db.DSN)
	require.NoError(t, err)
	require.Equal(t, id, again)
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
