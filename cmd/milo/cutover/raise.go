package cutover

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"k8s.io/apimachinery/pkg/api/resource"

	"go.miloapis.com/milo/pkg/storage/cockroach"
	"go.miloapis.com/milo/pkg/storage/migration"
)

// raiseFlags tune how etcd's revision is raised.
type raiseFlags struct {
	workers      int
	compactEvery int64
	maxDBSize    resource.Quantity
}

func defaultRaiseFlags() raiseFlags {
	return raiseFlags{workers: 64, compactEvery: 100_000, maxDBSize: resource.MustParse("1.5Gi")}
}

func (f *raiseFlags) add(fs *pflag.FlagSet) {
	fs.IntVar(&f.workers, "raise-workers", f.workers, "How many writes raising etcd's revision keeps in flight.")
	fs.Int64Var(&f.compactEvery, "raise-compact-every", f.compactEvery, "How many revisions pass between compactions while raising etcd's revision. Each compaction keeps that many revisions of history.")
	fs.Var(&quantityFlag{&f.maxDBSize}, "raise-max-db-size", "Stop raising etcd's revision once any member's database takes more than this, such as 1.5Gi. Keep it under etcd's quota, which counts the space the database takes, not only what it holds.")
}

func (f raiseFlags) options() migration.RaiseOptions {
	return migration.RaiseOptions{Workers: f.workers, CompactEvery: f.compactEvery, MaxDBSize: f.maxDBSize.Value()}
}

// quantityFlag is a resource.Quantity as a flag.
type quantityFlag struct{ q *resource.Quantity }

func (f *quantityFlag) String() string { return f.q.String() }
func (f *quantityFlag) Type() string   { return "quantity" }
func (f *quantityFlag) Set(s string) error {
	q, err := resource.ParseQuantity(s)
	if err != nil {
		return err
	}
	*f.q = q
	return nil
}

func newRaiseRevisionCommand() *cobra.Command {
	var etcd etcdFlags
	raise := defaultRaiseFlags()
	var dsn string
	var to, margin int64
	cmd := &cobra.Command{
		Use:   "raise-revision",
		Short: "Raise etcd's revision ahead of a move back from CockroachDB",
		Long: "Writes to a key outside every API server's prefix until etcd's revision reaches --to, or CockroachDB's highest revision plus --margin. " +
			"Run it while the API servers still run on CockroachDB, so a move back only has a small remainder to raise while writes are paused. " +
			"The margin has to cover CockroachDB's writes until that move starts. It compacts as it goes, keeping recent history for the other API servers on etcd.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if (to == 0) == (dsn == "") {
				return errors.New("set one of --to and --cockroachdb-dsn")
			}
			c, _, err := etcd.connect(cmd.Context())
			if err != nil {
				return err
			}
			defer c.Close()
			target := to
			if dsn != "" {
				highest, err := cockroach.HighestRevision(cmd.Context(), cockroach.Database{DSN: dsn}, nil)
				if err != nil {
					return err
				}
				target = highest + margin
			}
			if err := migration.RaiseEtcdRevision(cmd.Context(), c, target, raise.options()); err != nil {
				return err
			}
			rev, err := migration.EtcdRevision(cmd.Context(), c)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "etcd's revision is %d, at or above %d\n", rev, target)
			return nil
		},
	}
	etcd.add(cmd.Flags())
	raise.add(cmd.Flags())
	cmd.Flags().Int64Var(&to, "to", 0, "The revision to raise etcd's to.")
	cmd.Flags().StringVar(&dsn, "cockroachdb-dsn", "", "Raise etcd's revision past this CockroachDB database's highest, plus --margin.")
	cmd.Flags().Int64Var(&margin, "margin", 0, "How far past CockroachDB's highest revision to raise etcd's.")
	return cmd
}
