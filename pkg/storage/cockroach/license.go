package cockroach

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// insufficientPrivilege is the SQLSTATE of a statement the user may not run.
const insufficientPrivilege = "42501"

// Licensed reports whether the cluster behind dsn has a license, and whether
// it could tell: a user without the VIEWCLUSTERSETTING privilege can't read
// the license, and one without admin may see it redacted.
func Licensed(ctx context.Context, dsn string) (licensed, known bool, err error) {
	err = withPool(ctx, Database{DSN: dsn}, func(pool *pgxpool.Pool) error {
		var license string
		err := pool.QueryRow(ctx, `SHOW CLUSTER SETTING enterprise.license`).Scan(&license)
		if pe, ok := errors.AsType[*pgconn.PgError](err); ok && pe.Code == insufficientPrivilege {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read the license: %w", err)
		}
		licensed, known = license != "", license != "<redacted>"
		return nil
	})
	return licensed, known, err
}
