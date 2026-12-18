package cockroach

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// DatabaseIdentity names the database at dsn by the random ID its schema
// migration gave it in storage_migration, so a storage migration can tell whether two clients
// reach the same one.
func DatabaseIdentity(ctx context.Context, dsn string) (id string, err error) {
	err = withPool(ctx, Database{DSN: dsn}, func(pool *pgxpool.Pool) error {
		id, err = databaseIdentity(ctx, pool)
		return err
	})
	return id, err
}

// Database is a database at DSN that each connection checks is ID, as
// DatabaseIdentity names it, before it is used. An empty ID skips the check.
type Database struct {
	DSN, ID string
}

// connect opens a pool to d with at least conns connections, or pgxpool's
// default when conns is 0.
func (d Database) connect(ctx context.Context, conns int32) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(d.DSN)
	if err != nil {
		return nil, fmt.Errorf("parse the cockroachdb address: %w", err)
	}
	cfg.MaxConns = max(cfg.MaxConns, conns)
	if d.ID != "" {
		cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
			id, err := databaseIdentity(ctx, conn)
			if err == nil && id != d.ID {
				err = refusal{fmt.Errorf("the database is %s, not %s", id, d.ID)}
			}
			return err
		}
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connect to cockroachdb: %w", err)
	}
	return pool, nil
}

// Identity returns the database b reaches, as [DatabaseIdentity] names it.
func (b *Backend) Identity(ctx context.Context) (string, error) {
	return databaseIdentity(ctx, b.pool)
}

// RevisionFloor returns every project's revision before its first write, as
// b read it when it opened.
func (b *Backend) RevisionFloor() int64 { return b.floor }

// WritesUnderWay returns how many writes to Leases, or to anything else,
// may still land, including those whose callers gave up once their batch
// started.
func (b *Backend) WritesUnderWay(leases bool) int64 { return b.underWay.load(leases) }

func databaseIdentity(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}) (string, error) {
	var id string
	if err := q.QueryRow(ctx, `SELECT database_id::STRING FROM storage_migration`).Scan(&id); err != nil {
		return "", fmt.Errorf("read the database's identity: %w", err)
	}
	return "cockroachdb:" + id, nil
}
