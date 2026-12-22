package cutover

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"go.etcd.io/etcd/client/pkg/v3/transport"
	clientv3 "go.etcd.io/etcd/client/v3"

	"go.miloapis.com/milo/pkg/storage/cockroach"
	"go.miloapis.com/milo/pkg/storage/migration"
)

// etcdFlags are the API server's etcd flags.
type etcdFlags struct {
	servers                   []string
	caFile, certFile, keyFile string
	prefix                    string
}

func (f *etcdFlags) add(fs *pflag.FlagSet) {
	fs.StringSliceVar(&f.servers, "etcd-servers", nil, "etcd servers to connect to, the same as the API server's --etcd-servers.")
	fs.StringVar(&f.caFile, "etcd-cafile", "", "The API server's --etcd-cafile.")
	fs.StringVar(&f.certFile, "etcd-certfile", "", "The API server's --etcd-certfile.")
	fs.StringVar(&f.keyFile, "etcd-keyfile", "", "The API server's --etcd-keyfile.")
	fs.StringVar(&f.prefix, "etcd-prefix", "", "The API server's --etcd-prefix, under which etcd keeps the shared resources.")
}

// connect returns a client for the etcd servers and the layout of the API
// server's keys.
func (f *etcdFlags) connect(ctx context.Context) (*clientv3.Client, migration.EtcdLayout, error) {
	if len(f.servers) == 0 || f.prefix == "" {
		return nil, migration.EtcdLayout{}, errors.New("--etcd-servers and --etcd-prefix are required")
	}
	layout, err := migration.NewEtcdLayout(f.prefix)
	if err != nil {
		return nil, migration.EtcdLayout{}, err
	}
	cfg := clientv3.Config{Endpoints: f.servers, DialTimeout: 10 * time.Second, Context: ctx}
	if f.caFile != "" || f.certFile != "" {
		tlsInfo := transport.TLSInfo{TrustedCAFile: f.caFile, CertFile: f.certFile, KeyFile: f.keyFile}
		if cfg.TLS, err = tlsInfo.ClientConfig(); err != nil {
			return nil, migration.EtcdLayout{}, fmt.Errorf("load the etcd TLS files: %w", err)
		}
	}
	c, err := clientv3.New(cfg)
	if err != nil {
		return nil, migration.EtcdLayout{}, fmt.Errorf("connect to etcd: %w", err)
	}
	return c, layout, nil
}

func addDSNFlag(fs *pflag.FlagSet, dsn *string) {
	fs.StringVar(dsn, "cockroachdb-dsn", "", "Connection string for the CockroachDB database, the same as the API server's --cockroachdb-dsn.")
}

// readFlags select what import and compare read: etcd's objects at one
// revision, and the CockroachDB database.
type readFlags struct {
	etcd     etcdFlags
	revision int64
	dsn      string
}

func (f *readFlags) add(fs *pflag.FlagSet) {
	f.etcd.add(fs)
	fs.Int64Var(&f.revision, "etcd-revision", 0, "The etcd revision to read at. Zero reads at the current revision.")
	addDSNFlag(fs, &f.dsn)
}

// readEtcd connects to etcd and returns the client, which the caller closes,
// the layout, the revision to read at, and the objects at that revision.
func (f *readFlags) readEtcd(ctx context.Context) (*clientv3.Client, migration.EtcdLayout, int64, iter.Seq2[cockroach.Object, error], error) {
	c, layout, err := f.etcd.connect(ctx)
	if err != nil {
		return nil, migration.EtcdLayout{}, 0, nil, err
	}
	rev := f.revision
	if rev == 0 {
		if rev, err = migration.EtcdRevision(ctx, c); err != nil {
			c.Close()
			return nil, migration.EtcdLayout{}, 0, nil, err
		}
	}
	return c, layout, rev, migration.ReadEtcd(ctx, c, layout, rev), nil
}

func newImportCommand() *cobra.Command {
	var read readFlags
	var buffer int64
	cmd := &cobra.Command{
		Use:   "import",
		Short: "Copy the API server's objects from etcd into CockroachDB",
		Long: "Copies every object the API server keeps in etcd, as of one etcd revision, into an empty CockroachDB database with its revision, " +
			"then sets every project's revision before its first write to that revision plus --revision-buffer. " +
			"The buffer has to exceed how far etcd's revision moves until no etcd-backed API server is left, so that every revision a client holds is below it. " +
			"It reads etcd and changes nothing there. Compare the copy with \"milo cutover compare\" afterwards.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if read.dsn == "" || buffer <= 0 {
				return errors.New("--cockroachdb-dsn and a positive --revision-buffer are required")
			}
			c, layout, rev, objects, err := read.readEtcd(cmd.Context())
			if err != nil {
				return err
			}
			defer c.Close()
			source, err := migration.EtcdIdentity(cmd.Context(), c, layout)
			if err != nil {
				return err
			}
			floor := rev + buffer
			from := cockroach.EtcdCopy{Revision: rev, Floor: floor, Etcd: source}
			if err := cockroach.ImportFromEtcd(cmd.Context(), cockroach.Database{DSN: read.dsn}, from, objects); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "imported the objects at etcd revision %d; every project's revisions continue from %d\n", rev, floor)
			return nil
		},
	}
	read.add(cmd.Flags())
	cmd.Flags().Int64Var(&buffer, "revision-buffer", 0, "How far above the etcd revision every project's revisions continue.")
	return cmd
}

func newCompareCommand() *cobra.Command {
	var read readFlags
	cmd := &cobra.Command{
		Use:   "compare",
		Short: "Compare the API server's objects in CockroachDB with etcd",
		Long: "Reads every object the API server keeps in etcd, as of one etcd revision, and every live object in CockroachDB, " +
			"and names each one that is missing, extra, or has another revision or value. It fails when any differs.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if read.dsn == "" {
				return errors.New("--cockroachdb-dsn is required")
			}
			c, _, rev, objects, err := read.readEtcd(cmd.Context())
			if err != nil {
				return err
			}
			defer c.Close()
			n, diffs, err := migration.Compare(objects, cockroach.ReadObjects(cmd.Context(), cockroach.Database{DSN: read.dsn}))
			if err != nil {
				return err
			}
			for _, d := range diffs {
				fmt.Fprintln(cmd.OutOrStdout(), d)
			}
			if len(diffs) > 0 {
				return fmt.Errorf("%d of %d objects at etcd revision %d differ in CockroachDB", len(diffs), n, rev)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "CockroachDB holds the %d objects etcd holds at revision %d\n", n, rev)
			return nil
		},
	}
	read.add(cmd.Flags())
	return cmd
}
