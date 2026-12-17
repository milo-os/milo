package cutover

import (
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/spf13/cobra"

	"go.miloapis.com/milo/pkg/storage/cockroach"
)

func newResetCockroachDBCommand() *cobra.Command {
	var dsn, confirm string
	cmd := &cobra.Command{
		Use:   "reset-cockroachdb",
		Short: "Empty the CockroachDB database a move back to etcd left behind",
		Long: "Removes every object and the revision floor from the CockroachDB database, including objects API servers wrote while they ran on it, " +
			"so a later move from etcd can import into it. Run it only once no API server uses the database, such as after a move back to etcd " +
			"you no longer need to undo. --confirm-database must name the database in --cockroachdb-dsn.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := pgx.ParseConfig(dsn)
			if err != nil {
				return fmt.Errorf("parse --cockroachdb-dsn: %w", err)
			}
			if cfg.Database == "" || confirm != cfg.Database {
				return fmt.Errorf("--confirm-database must be %q, the database in --cockroachdb-dsn", cfg.Database)
			}
			removed, err := cockroach.EmptyDatabase(cmd.Context(), cockroach.Database{DSN: dsn})
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "removed %d objects and the revision floor from %s\n", removed, cfg.Database)
			return nil
		},
	}
	cmd.Flags().StringVar(&dsn, "cockroachdb-dsn", "", "Connection string for the CockroachDB database.")
	cmd.Flags().StringVar(&confirm, "confirm-database", "", "The name of the database to empty, which must match --cockroachdb-dsn.")
	return cmd
}
