package cockroach

import (
	"context"
	"errors"
	"fmt"
	"iter"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/errgroup"
)

// An Object is a live object as the storage keeps it: its project, "" for
// shared resources, its key within the project, its revision and its stored
// value, which the transformer has already encoded.
type Object struct {
	Project  string
	Key      string
	Revision int64
	Value    []byte
}

// importBatch and importBatchBytes are how many objects, and how many bytes
// of their keys and values, one import statement writes at most. CockroachDB
// refuses a statement over 16 MiB by default
// (sql.conn.max_read_buffer_message_size), and an object can be over 1 MiB,
// so a batch closes at whichever limit it reaches first.
const (
	importBatch      = 500
	importBatchBytes = 4 << 20
)

// withPool connects to the database at dsn for the length of f.
func withPool(ctx context.Context, dsn string, f func(*pgxpool.Pool) error) error {
	return withPoolOf(ctx, dsn, 0, f)
}

// withPoolOf is withPool with at least conns connections, or pgxpool's
// default when conns is 0.
func withPoolOf(ctx context.Context, dsn string, conns int32, f func(*pgxpool.Pool) error) error {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return fmt.Errorf("parse the cockroachdb address: %w", err)
	}
	cfg.MaxConns = max(cfg.MaxConns, conns)
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return fmt.Errorf("connect to cockroachdb: %w", err)
	}
	defer pool.Close()
	return f(pool)
}

// ImportFromEtcd writes objects copied from etcd at revision rev into the
// database at dsn, keeping their revisions, then sets floor as every project's
// revision before its first write. floor must be above every etcd revision a
// client can hold, so that the API servers answer those revisions with 410
// Gone. When frozen is set, every write but a Lease's stopped at rev for good,
// and the API servers instead continue a watch from rev up to the floor from
// the floor. It refuses a database that API servers have written to or that
// an import has finished in. An import that fails can run again, and the copy
// has to be compared with etcd afterwards, since a retry with other objects
// leaves the first one's behind.
func ImportFromEtcd(ctx context.Context, dsn string, rev, floor int64, frozen bool, objects iter.Seq2[Object, error]) error {
	if rev <= 0 || rev >= floor {
		return fmt.Errorf("the copied revision %d has to be from 1 to below the floor %d", rev, floor)
	}
	return withPoolOf(ctx, dsn, importWriters, func(pool *pgxpool.Pool) error {
		if err := checkImportTarget(ctx, pool); err != nil {
			return err
		}
		if err := importObjects(ctx, pool, rev, objects); err != nil {
			return err
		}
		var frozenRev *int64
		if frozen {
			frozenRev = &rev
		}
		if _, err := pool.Exec(ctx, `UPDATE storage_migration SET revision_before_first_write = $1, frozen_revision = $2`,
			floor, frozenRev); err != nil {
			return fmt.Errorf("set the revision floor: %w", err)
		}
		return nil
	})
}

// importWriters is how many import statements run at once. Each waits on a
// replicated write, so they overlap rather than queue.
const importWriters = 8

// projectBatch is one import statement's objects, all of one project.
type projectBatch struct {
	project string
	rows    upsertRows
}

// importObjects writes objects in batches, importWriters statements at a time,
// while it reads them. Objects come from one etcd revision, so no key appears
// twice and the batches can land in any order.
func importObjects(ctx context.Context, pool *pgxpool.Pool, rev int64, objects iter.Seq2[Object, error]) error {
	g, ctx := errgroup.WithContext(ctx)
	batches := make(chan projectBatch, importWriters)
	for range importWriters {
		g.Go(func() error {
			for b := range batches {
				if _, err := pool.Exec(ctx, importSQL, b.project, b.rows.keys, b.rows.revs, b.rows.values); err != nil {
					return fmt.Errorf("import objects of project %q: %w", b.project, err)
				}
			}
			return nil
		})
	}
	g.Go(func() error {
		defer close(batches)
		var batch projectBatch
		var size int
		send := func() error {
			if len(batch.rows.keys) == 0 {
				return nil
			}
			select {
			case batches <- batch:
			case <-ctx.Done():
				return ctx.Err()
			}
			batch, size = projectBatch{}, 0
			return nil
		}
		for o, err := range objects {
			switch {
			case err != nil:
				return err
			case o.Key == "":
				return fmt.Errorf("object in project %q has no key", o.Project)
			case o.Revision <= 0 || o.Revision > rev:
				return fmt.Errorf("object %q in project %q has revision %d, outside 1 to the copied revision %d", o.Key, o.Project, o.Revision, rev)
			}
			if o.Project != batch.project || len(batch.rows.keys) == importBatch || size+len(o.Key)+len(o.Value) > importBatchBytes {
				if err := send(); err != nil {
					return err
				}
				batch.project = o.Project
			}
			batch.rows.add(o.Key, o.Revision, false, o.Value)
			size += len(o.Key) + len(o.Value)
		}
		return send()
	})
	return g.Wait()
}

// CheckImportTarget fails unless the database at dsn is one an import from
// etcd can write to: its schema is current, and no import finished in it and
// no API server wrote to it.
func CheckImportTarget(ctx context.Context, dsn string) error {
	if err := checkSchema(ctx, dsn); err != nil {
		return err
	}
	return withPool(ctx, dsn, func(pool *pgxpool.Pool) error { return checkImportTarget(ctx, pool) })
}

// ResetImport removes what an import from etcd wrote to the database at dsn,
// its objects and its floor, so an import can run again. It refuses a
// database API servers have written to, other than to Leases, which servers
// write while a move hands leader election over to them.
func ResetImport(ctx context.Context, dsn string) error {
	return withPool(ctx, dsn, func(pool *pgxpool.Pool) error {
		var written bool
		if err := pool.QueryRow(ctx, resetRefusedSQL).Scan(&written); err != nil {
			return fmt.Errorf("check the database: %w", err)
		}
		if written {
			return errors.New("API servers have written to this database, so it holds more than an import")
		}
		return emptyTables(ctx, pool)
	})
}

// EmptyDatabase removes every object from the database at dsn, and its floor,
// even objects API servers wrote, and returns how many live objects it
// removed. Run it only once no API server uses the database, such as after a
// move back to etcd, so a later move can import into it.
func EmptyDatabase(ctx context.Context, dsn string) (int64, error) {
	var live int64
	err := withPool(ctx, dsn, func(pool *pgxpool.Pool) error {
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM objects WHERE key <> '' AND NOT deleted`).Scan(&live); err != nil {
			return fmt.Errorf("count the objects: %w", err)
		}
		return emptyTables(ctx, pool)
	})
	return live, err
}

// resetRefusedSQL is whether API servers wrote to the database other than to
// Leases. Their writes are above the floor, and without a floor, no server
// started on the import yet, so any write is theirs.
const resetRefusedSQL = `SELECT CASE WHEN EXISTS (SELECT 1 FROM storage_migration WHERE revision_before_first_write IS NOT NULL)
	THEN EXISTS (SELECT 1 FROM objects AS o, storage_migration AS f
		WHERE o.key <> '' AND o.key NOT LIKE '/leases/%' AND o.rv > f.revision_before_first_write)
	ELSE EXISTS (SELECT 1 FROM objects WHERE key = '')
	END`

// emptyTables removes every object and the revision floor.
func emptyTables(ctx context.Context, pool *pgxpool.Pool) error {
	if _, err := pool.Exec(ctx, `TRUNCATE objects, expirations`); err != nil {
		return fmt.Errorf("remove the objects: %w", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE storage_migration SET revision_before_first_write = NULL, frozen_revision = NULL`); err != nil {
		return fmt.Errorf("remove the revision floor: %w", err)
	}
	return nil
}

// ExpiringObjects returns how many live objects in the database at dsn
// expire, which etcd would need leases for.
func ExpiringObjects(ctx context.Context, dsn string) (int64, error) {
	var n int64
	err := withPool(ctx, dsn, func(pool *pgxpool.Pool) error {
		err := pool.QueryRow(ctx, `SELECT count(*) FROM expirations AS e
			JOIN objects AS o ON o.project = e.project AND o.key = e.key AND o.rv = e.rv AND NOT o.deleted`).Scan(&n)
		if err != nil {
			return fmt.Errorf("count expiring objects: %w", err)
		}
		return nil
	})
	return n, err
}

// importSQL writes one project's objects, passed as one array per column. It
// writes no counter row, so every project reads as at the floor.
const importSQL = `UPSERT INTO objects (project, key, rv, value)
	SELECT $1, k, r, v FROM unnest($2::STRING[], $3::INT8[], $4::BYTES[]) AS w (k, r, v)`

// checkImportTarget refuses a database with a revision floor, or with a
// counter row, which only API servers write.
func checkImportTarget(ctx context.Context, pool *pgxpool.Pool) error {
	var floored, written bool
	err := pool.QueryRow(ctx, `SELECT
		EXISTS (SELECT 1 FROM storage_migration WHERE revision_before_first_write IS NOT NULL),
		EXISTS (SELECT 1 FROM objects WHERE key = '')`).Scan(&floored, &written)
	switch {
	case err != nil:
		return fmt.Errorf("check the database is empty: %w", err)
	case floored:
		return errors.New("an import from etcd already finished in this database")
	case written:
		return errors.New("API servers have written to this database")
	}
	return nil
}

// ReadObjects returns every live object in the database at dsn, ordered by
// project and key, in one consistent read.
func ReadObjects(ctx context.Context, dsn string) iter.Seq2[Object, error] {
	return readObjects(ctx, dsn, `value`, `key <> ''`)
}

// ReadKeys is ReadObjects without the values.
func ReadKeys(ctx context.Context, dsn string) iter.Seq2[Object, error] {
	return readObjects(ctx, dsn, `NULL::BYTES`, `key <> ''`)
}

// ReadLeases is ReadObjects for coordination.k8s.io Leases only.
func ReadLeases(ctx context.Context, dsn string) iter.Seq2[Object, error] {
	return readObjects(ctx, dsn, `value`, `key LIKE '/leases/%'`)
}

// readObjects returns the live objects where holds, with value as their
// value, ordered by project and key, in one consistent read.
func readObjects(ctx context.Context, dsn, value, where string) iter.Seq2[Object, error] {
	return func(yield func(Object, error) bool) {
		err := withPool(ctx, dsn, func(pool *pgxpool.Pool) error {
			rows, _ := pool.Query(ctx, `SELECT project, key, rv, `+value+` FROM objects WHERE `+where+` AND NOT deleted ORDER BY project, key`)
			defer rows.Close()
			for rows.Next() {
				var o Object
				if err := rows.Scan(&o.Project, &o.Key, &o.Revision, &o.Value); err != nil {
					return err
				}
				if !yield(o, nil) {
					return nil
				}
			}
			return rows.Err()
		})
		if err != nil {
			yield(Object{}, err)
		}
	}
}

// WriteObjects writes puts and deletes the keys in deletes in one project of
// the database at dsn, the way API servers write: each change gets the
// project's next revision, above the floor, and reaches watches through the
// feed. A delete of a key with no live object changes nothing. It writes in
// transactions of at most importBatch objects and importBatchBytes bytes, one
// after another. Run it only while no API server writes to the project, since
// it doesn't check what changed since its caller read.
func WriteObjects(ctx context.Context, dsn, project string, puts []Object, deletes []string) error {
	return withPool(ctx, dsn, func(pool *pgxpool.Pool) error {
		floor, err := readRevisionFloor(ctx, pool)
		if err != nil {
			return err
		}
		for len(puts) > 0 {
			n, size := 0, 0
			for n < len(puts) && n < importBatch && (n == 0 || size+len(puts[n].Key)+len(puts[n].Value) <= importBatchBytes) {
				size += len(puts[n].Key) + len(puts[n].Value)
				n++
			}
			if err := writeObjects(ctx, pool, floor, project, puts[:n], nil); err != nil {
				return err
			}
			puts = puts[n:]
		}
		for len(deletes) > 0 {
			n := min(len(deletes), importBatch)
			if err := writeObjects(ctx, pool, floor, project, nil, deletes[:n]); err != nil {
				return err
			}
			deletes = deletes[n:]
		}
		return nil
	})
}

// writeObjects is WriteObjects for one transaction.
func writeObjects(ctx context.Context, pool *pgxpool.Pool, floor int64, project string, puts []Object, deletes []string) error {
	return pgx.BeginTxFunc(ctx, pool, pgx.TxOptions{IsoLevel: pgx.Serializable}, func(tx pgx.Tx) error {
		keys := []string{""}
		for _, o := range puts {
			keys = append(keys, o.Key)
		}
		keys = append(keys, deletes...)
		rows, _ := tx.Query(ctx, keysSQL+` FOR UPDATE`, project, keys)
		counter := floor
		live := map[string]bool{}
		var key string
		var rev int64
		var deleted bool
		var value []byte
		if _, err := pgx.ForEachRow(rows, []any{&key, &rev, &deleted, &value}, func() error {
			switch {
			case key == "":
				counter = rev
			case !deleted:
				live[key] = true
			}
			return nil
		}); err != nil {
			return fmt.Errorf("read project %q: %w", project, err)
		}
		var w upsertRows
		for _, o := range puts {
			w.add(o.Key, counter+int64(len(w.keys))+1, false, o.Value)
		}
		for _, k := range deletes {
			if live[k] {
				w.add(k, counter+int64(len(w.keys))+1, true, []byte{})
			}
		}
		if len(w.keys) == 0 {
			return nil
		}
		if _, err := tx.Exec(ctx, upsertSQL, project, w.keys, w.revs, w.deleted, w.values, counter+int64(len(w.keys))); err != nil {
			return fmt.Errorf("write project %q: %w", project, err)
		}
		return nil
	})
}

// HighestRevision returns the highest revision any project in the database at
// dsn has issued, or the floor, which every project without a write is at,
// when that is higher. A client can hold no higher revision.
func HighestRevision(ctx context.Context, dsn string) (int64, error) {
	var floor, highest int64
	err := withPool(ctx, dsn, func(pool *pgxpool.Pool) error {
		var err error
		if floor, err = readRevisionFloor(ctx, pool); err != nil {
			return err
		}
		if err := pool.QueryRow(ctx, `SELECT COALESCE(max(rv), 0) FROM objects WHERE key = ''`).Scan(&highest); err != nil {
			return fmt.Errorf("read the highest revision: %w", err)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return max(highest, floor), nil
}

// ImportedRevisionFloor returns the floor an import from etcd set in the
// database at dsn, and whether one did.
func ImportedRevisionFloor(ctx context.Context, dsn string) (floor int64, imported bool, err error) {
	err = withPool(ctx, dsn, func(pool *pgxpool.Pool) error {
		floor, imported, err = importedRevisionFloor(ctx, pool)
		return err
	})
	return floor, imported, err
}

func importedRevisionFloor(ctx context.Context, pool *pgxpool.Pool) (int64, bool, error) {
	var floor *int64
	if err := pool.QueryRow(ctx, `SELECT revision_before_first_write FROM storage_migration`).Scan(&floor); err != nil {
		return 0, false, fmt.Errorf("read the revision floor: %w", err)
	}
	if floor == nil {
		return 0, false, nil
	}
	return *floor, true, nil
}

// readFrozenRevision returns the etcd revision an import copied at after
// writes stopped for good, or 0 when no import set one.
func readFrozenRevision(ctx context.Context, pool *pgxpool.Pool) (int64, error) {
	var rev int64
	if err := pool.QueryRow(ctx, `SELECT COALESCE(frozen_revision, 0) FROM storage_migration`).Scan(&rev); err != nil {
		return 0, fmt.Errorf("read the frozen revision: %w", err)
	}
	return rev, nil
}

// readRevisionFloor returns every project's revision before its first write:
// the floor an import from etcd set, or initialRevision without one.
func readRevisionFloor(ctx context.Context, pool *pgxpool.Pool) (int64, error) {
	floor, imported, err := importedRevisionFloor(ctx, pool)
	if err != nil || imported {
		return floor, err
	}
	return initialRevision, nil
}
