package cutover

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	clientv3 "go.etcd.io/etcd/client/v3"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/transport"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	infracluster "go.miloapis.com/milo/internal/infra-cluster"
	infrav1alpha1 "go.miloapis.com/milo/pkg/apis/infrastructure/v1alpha1"
	"go.miloapis.com/milo/pkg/storage/migration"
)

func newRunCommand() *cobra.Command {
	var etcd etcdFlags
	infraCluster := infracluster.Options{KubeconfigFile: "-"}
	var storageMigration, dsn string
	var allowUnlicensed bool
	var metrics metricsFlags
	metricsPort := 6443
	serverPoll := 500 * time.Millisecond
	sourceWatchHold := 55 * time.Second
	revisionSample := 30 * time.Second
	leaseHandoffTimeout := 5 * time.Second
	raise := defaultRaiseFlags()
	cmd := &cobra.Command{
		Use:   "run",
		Short: "Run the phases of a StorageMigration",
		Long: "Runs the phases of a StorageMigration in the infrastructure cluster, one after another, and records each in its status: " +
			"Preflight checks the servers, a recent etcd backup and both storages while writes still work, ReadOnly makes the servers read-only and records the source's revision, Copy copies and compares the objects, " +
			"Start starts the destination's servers, Switch moves Lease writes and then the Services to them, Drain stops the source's servers taking requests, " +
			"Check confirms nothing changed either storage since, AllowWrites makes the destination's servers read-write, and Finish removes what the move left behind once the source's servers exit. " +
			"It moves from etcd to CockroachDB, or back: going back raises etcd's revision past CockroachDB's first, which raise-revision can do ahead of time. " +
			"It reads each server's state from the metrics of the Deployment's pods. " +
			"It waits at each phase listed in spec.gates until the gate is removed, and at a phase that failed until the spec changes. " +
			"With spec.abort, it undoes a move that hasn't reached Switch instead. " +
			"Run it as a Job; a run that stops carries on from the status. It exits once every phase is done.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			namespace, name, ok := strings.Cut(storageMigration, "/")
			if !ok || namespace == "" || name == "" || dsn == "" {
				return errors.New("--storage-migration as <namespace>/<name> and --cockroachdb-dsn are required")
			}
			if serverPoll <= 0 {
				// A phase waits by asking to run again after the poll, so with
				// none it would move on without waiting.
				return fmt.Errorf("--server-poll-interval has to be positive, got %s", serverPoll)
			}
			if leaseHandoffTimeout <= 2*serverPoll {
				// The handoff waits a poll or more for the destination's
				// servers to take Lease writes.
				return fmt.Errorf("--lease-handoff-timeout has to be over twice --server-poll-interval %s, got %s", serverPoll, leaseHandoffTimeout)
			}
			metricsClient, err := metrics.client()
			if err != nil {
				return err
			}
			c, layout, err := etcd.connect(cmd.Context())
			if err != nil {
				return err
			}
			defer c.Close()
			ctrl.SetLogger(klog.NewKlogr())
			config, err := infraCluster.GetClient()
			if err != nil {
				return err
			}
			mgr, err := newManager(config, namespace, name)
			if err != nil {
				return err
			}
			stores, uid, err := storesFor(cmd.Context(), mgr.GetAPIReader(), types.NamespacedName{Namespace: namespace, Name: name},
				dsn, allowUnlicensed, c, layout, raise.options())
			if err != nil {
				return err
			}
			ctx, stop := context.WithCancelCause(cmd.Context())
			defer stop(nil)
			r := &migration.StorageMigrationReconciler{
				Reader:              mgr.GetAPIReader(),
				Client:              mgr.GetClient(),
				Stores:              stores,
				EtcdLayout:          layout,
				Servers:             migration.NewPodServers(mgr.GetAPIReader(), metricsPort, metricsClient),
				ServerPoll:          serverPoll,
				SourceWatchHold:     sourceWatchHold,
				RevisionSample:      revisionSample,
				LeaseHandoffTimeout: leaseHandoffTimeout,
				Done:                func() { stop(nil) },
				UID:                 uid,
				Stop:                stop,
			}
			if err := r.SetupWithManager(mgr); err != nil {
				return err
			}
			if err := mgr.Start(ctx); err != nil {
				return err
			}
			if err := cmd.Context().Err(); err != nil {
				return err
			}
			if err := context.Cause(ctx); !errors.Is(err, context.Canceled) {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "StorageMigration %s is done\n", storageMigration)
			return nil
		},
	}
	etcd.add(cmd.Flags())
	infraCluster.AddFlags(cmd.Flags())
	cmd.Flags().StringVar(&storageMigration, "storage-migration", "", "The StorageMigration to run, as <namespace>/<name>, in the infrastructure cluster.")
	addDSNFlag(cmd.Flags(), &dsn)
	cmd.Flags().BoolVar(&allowUnlicensed, "allow-unlicensed-cockroachdb", false, "Run the move with an unlicensed CockroachDB, which can be throttled to a few transactions at once; for rehearsals.")
	cmd.Flags().DurationVar(&sourceWatchHold, "source-watch-hold", sourceWatchHold, "How long after writes stop Switch starts, and with it Drain stopping the source's servers. "+
		"With their 10s shutdown delay, their watches stay open over a minute, so each gets a bookmark at the source's last revision and a move to CockroachDB resumes it rather than listing again.")
	cmd.Flags().IntVar(&metricsPort, "metrics-port", metricsPort, "The API servers' secure port, where each pod serves /metrics.")
	metrics.add(cmd.Flags())
	raise.add(cmd.Flags())
	cmd.Flags().DurationVar(&revisionSample, "revision-sample", revisionSample, "How long Preflight watches the source's revision to learn how fast it moves, "+
		"which the move's revisionBuffer has to cover.")
	cmd.Flags().DurationVar(&leaseHandoffTimeout, "lease-handoff-timeout", leaseHandoffTimeout, "How long Switch may leave both sides without Lease writes "+
		"before it gives the source them back and aborts; keep it well below leader election's renew deadline.")
	cmd.Flags().DurationVar(&serverPoll, "server-poll-interval", serverPoll, "How often to read the servers' metrics while waiting for them to be read-only with no write under way.")
	return cmd
}

// leaderElectionID names the Lease, in the StorageMigration's namespace, that
// a cutover holds while it runs, so two never change the same storage at once,
// as a Job's replacement pod and the one it replaces could.
const leaderElectionID = "milo-cutover"

// The cutover's leader election runs shorter than controller-runtime's
// defaults. A cutover that crashes while it moves Leases leaves controllers
// unable to renew theirs until the next one takes over, and those give up
// after about 10 seconds.
var (
	leaseDuration = 5 * time.Second
	renewDeadline = 3 * time.Second
	retryPeriod   = time.Second
)

// newManager returns a manager that caches the StorageMigration
// namespace/name, and other objects only in namespace, and runs only while it
// holds the cutover's Lease there.
func newManager(config *rest.Config, namespace, name string) (ctrl.Manager, error) {
	scheme := runtime.NewScheme()
	if err := errors.Join(clientgoscheme.AddToScheme(scheme), infrav1alpha1.AddToScheme(scheme)); err != nil {
		return nil, err
	}
	return ctrl.NewManager(config, ctrl.Options{
		Scheme:                        scheme,
		Metrics:                       metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress:        "0",
		LeaderElection:                true,
		LeaderElectionID:              leaderElectionID,
		LeaderElectionNamespace:       namespace,
		LeaderElectionReleaseOnCancel: true,
		LeaseDuration:                 &leaseDuration,
		RenewDeadline:                 &renewDeadline,
		RetryPeriod:                   &retryPeriod,
		Cache: cache.Options{
			DefaultNamespaces: map[string]cache.Config{namespace: {}},
			ByObject: map[client.Object]cache.ByObject{
				&infrav1alpha1.StorageMigration{}: {Field: fields.OneTermEqualSelector("metadata.name", name)},
			},
		},
	})
}

// storesFor returns the stores a StorageMigration moves between, from its
// spec: forward from etcd to CockroachDB, or back.
func storesFor(ctx context.Context, reader client.Reader, key types.NamespacedName, dsn string, allowUnlicensed bool, c *clientv3.Client,
	layout migration.EtcdLayout, raise migration.RaiseOptions) (migration.Stores, types.UID, error) {
	m := &infrav1alpha1.StorageMigration{}
	if err := reader.Get(ctx, key, m); err != nil {
		return nil, "", fmt.Errorf("read StorageMigration %s: %w", key, err)
	}
	switch [2]infrav1alpha1.StorageType{m.Spec.Source.Type, m.Spec.Destination.Type} {
	case [2]infrav1alpha1.StorageType{infrav1alpha1.StorageTypeEtcd, infrav1alpha1.StorageTypeCockroachDB}:
		return migration.EtcdToCockroachDB{Etcd: c, Layout: layout, DSN: dsn, AllowUnlicensed: allowUnlicensed}, m.UID, nil
	case [2]infrav1alpha1.StorageType{infrav1alpha1.StorageTypeCockroachDB, infrav1alpha1.StorageTypeEtcd}:
		return migration.CockroachDBToEtcd{DSN: dsn, Etcd: c, Layout: layout, Raise: raise, AllowUnlicensed: allowUnlicensed}, m.UID, nil
	}
	return nil, "", fmt.Errorf("StorageMigration %s moves from %s to %s, which isn't supported", key, m.Spec.Source.Type, m.Spec.Destination.Type)
}

// metricsFlags say how to reach the API servers' metrics endpoints.
type metricsFlags struct {
	serverName, caFile, certFile, keyFile, tokenFile string
}

func (f *metricsFlags) add(fs *pflag.FlagSet) {
	fs.StringVar(&f.serverName, "metrics-server-name", "", "The name the API servers' certificate holds, such as the Service's DNS name, which verifies each pod's metrics endpoint.")
	fs.StringVar(&f.caFile, "metrics-ca-file", "", "A CA bundle that verifies the API servers' certificate. If unset, the system's roots verify it.")
	fs.StringVar(&f.certFile, "metrics-cert-file", "", "A client certificate to authenticate to the metrics endpoints with, with --metrics-key-file.")
	fs.StringVar(&f.keyFile, "metrics-key-file", "", "The key of --metrics-cert-file.")
	fs.StringVar(&f.tokenFile, "metrics-token-file", "", "A file holding a bearer token for the metrics endpoints. If neither it nor --metrics-cert-file is set, the pod's service account token.")
}

// client returns a client that verifies the API servers' certificate, and
// sends the bearer token, if any, read again as the file changes, since the
// kubelet rotates a service account token while a move can sit at a gate.
func (f metricsFlags) client() (*http.Client, error) {
	if f.serverName == "" {
		return nil, errors.New("--metrics-server-name is required")
	}
	if (f.certFile == "") != (f.keyFile == "") {
		return nil, errors.New("--metrics-cert-file and --metrics-key-file go together")
	}
	tlsConfig := &tls.Config{ServerName: f.serverName}
	if f.caFile != "" {
		pem, err := os.ReadFile(f.caFile)
		if err != nil {
			return nil, err
		}
		tlsConfig.RootCAs = x509.NewCertPool()
		if !tlsConfig.RootCAs.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("%s holds no certificates", f.caFile)
		}
	}
	if f.certFile != "" {
		cert, err := tls.LoadX509KeyPair(f.certFile, f.keyFile)
		if err != nil {
			return nil, fmt.Errorf("load the metrics client certificate: %w", err)
		}
		tlsConfig.Certificates = []tls.Certificate{cert}
	}
	tokenFile := f.tokenFile
	if tokenFile == "" && f.certFile == "" {
		tokenFile = "/var/run/secrets/kubernetes.io/serviceaccount/token"
	}
	var rt http.RoundTripper = &http.Transport{TLSClientConfig: tlsConfig}
	if tokenFile != "" {
		var err error
		if rt, err = transport.NewBearerAuthWithRefreshRoundTripper("", tokenFile, rt); err != nil {
			return nil, fmt.Errorf("read the metrics token: %w", err)
		}
	}
	// The cutover reads the servers one after another while leaders wait to
	// renew, so a server that doesn't answer holds it up for 2s at most.
	return &http.Client{Timeout: 2 * time.Second, Transport: rt}, nil
}
