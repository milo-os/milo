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
	var metrics metricsFlags
	metricsPort := 6443
	serverPoll := 500 * time.Millisecond
	sourceWatchHold := 55 * time.Second
	raise := defaultRaiseFlags()
	cmd := &cobra.Command{
		Use:   "run",
		Short: "Run the phases of a StorageMigration",
		Long: "Runs the phases of a StorageMigration in the infrastructure cluster, one after another, and records each in its status: " +
			"Preflight checks the servers, a recent etcd backup and both storages while writes still work, ReadOnly makes the servers read-only and records the source's revision, Copy copies and compares the objects, " +
			"Start starts the destination's servers, Switch points the Service at them, Drain stops the source's servers taking requests, " +
			"Check confirms nothing changed either storage since, and AllowWrites makes the destination's servers read-write. " +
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
			metricsClient, token, err := metrics.client()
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
			stores, err := storesFor(cmd.Context(), mgr.GetAPIReader(), types.NamespacedName{Namespace: namespace, Name: name},
				dsn, c, layout, raise.options())
			if err != nil {
				return err
			}
			ctx, done := context.WithCancel(cmd.Context())
			defer done()
			r := &migration.StorageMigrationReconciler{
				Reader:          mgr.GetAPIReader(),
				Client:          mgr.GetClient(),
				Stores:          stores,
				EtcdLayout:      layout,
				Servers:         migration.PodServers{Reader: mgr.GetAPIReader(), Port: metricsPort, Client: metricsClient, Token: token},
				ServerPoll:      serverPoll,
				SourceWatchHold: sourceWatchHold,
				Done:            done,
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
			fmt.Fprintf(cmd.OutOrStdout(), "StorageMigration %s is done\n", storageMigration)
			return nil
		},
	}
	etcd.add(cmd.Flags())
	infraCluster.AddFlags(cmd.Flags())
	cmd.Flags().StringVar(&storageMigration, "storage-migration", "", "The StorageMigration to run, as <namespace>/<name>, in the infrastructure cluster.")
	addDSNFlag(cmd.Flags(), &dsn)
	cmd.Flags().DurationVar(&sourceWatchHold, "source-watch-hold", sourceWatchHold, "How long after writes stop Switch starts, and with it Drain stopping the source's servers. "+
		"With their 10s shutdown delay, their watches stay open over a minute, so each gets a bookmark at the source's last revision and a move to CockroachDB resumes it rather than listing again.")
	cmd.Flags().IntVar(&metricsPort, "metrics-port", metricsPort, "The API servers' secure port, where each pod serves /metrics.")
	metrics.add(cmd.Flags())
	raise.add(cmd.Flags())
	cmd.Flags().DurationVar(&serverPoll, "server-poll-interval", serverPoll, "How often to read the servers' metrics while waiting for them to be read-only with no write under way.")
	return cmd
}

// newManager returns a manager that caches the StorageMigration
// namespace/name, and other objects only in namespace.
func newManager(config *rest.Config, namespace, name string) (ctrl.Manager, error) {
	scheme := runtime.NewScheme()
	if err := errors.Join(clientgoscheme.AddToScheme(scheme), infrav1alpha1.AddToScheme(scheme)); err != nil {
		return nil, err
	}
	return ctrl.NewManager(config, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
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
func storesFor(ctx context.Context, reader client.Reader, key types.NamespacedName, dsn string, c *clientv3.Client,
	layout migration.EtcdLayout, raise migration.RaiseOptions) (migration.Stores, error) {
	m := &infrav1alpha1.StorageMigration{}
	if err := reader.Get(ctx, key, m); err != nil {
		return nil, fmt.Errorf("read StorageMigration %s: %w", key, err)
	}
	switch [2]infrav1alpha1.StorageType{m.Spec.Source.Type, m.Spec.Destination.Type} {
	case [2]infrav1alpha1.StorageType{infrav1alpha1.StorageTypeEtcd, infrav1alpha1.StorageTypeCockroachDB}:
		return migration.EtcdToCockroachDB{Etcd: c, Layout: layout, DSN: dsn}, nil
	case [2]infrav1alpha1.StorageType{infrav1alpha1.StorageTypeCockroachDB, infrav1alpha1.StorageTypeEtcd}:
		return migration.CockroachDBToEtcd{DSN: dsn, Etcd: c, Layout: layout, Raise: raise}, nil
	}
	return nil, fmt.Errorf("StorageMigration %s moves from %s to %s, which isn't supported", key, m.Spec.Source.Type, m.Spec.Destination.Type)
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
// the bearer token to send, if any.
func (f metricsFlags) client() (*http.Client, string, error) {
	if f.serverName == "" {
		return nil, "", errors.New("--metrics-server-name is required")
	}
	if (f.certFile == "") != (f.keyFile == "") {
		return nil, "", errors.New("--metrics-cert-file and --metrics-key-file go together")
	}
	tlsConfig := &tls.Config{ServerName: f.serverName}
	if f.caFile != "" {
		pem, err := os.ReadFile(f.caFile)
		if err != nil {
			return nil, "", err
		}
		tlsConfig.RootCAs = x509.NewCertPool()
		if !tlsConfig.RootCAs.AppendCertsFromPEM(pem) {
			return nil, "", fmt.Errorf("%s holds no certificates", f.caFile)
		}
	}
	if f.certFile != "" {
		cert, err := tls.LoadX509KeyPair(f.certFile, f.keyFile)
		if err != nil {
			return nil, "", fmt.Errorf("load the metrics client certificate: %w", err)
		}
		tlsConfig.Certificates = []tls.Certificate{cert}
	}
	tokenFile := f.tokenFile
	if tokenFile == "" && f.certFile == "" {
		tokenFile = "/var/run/secrets/kubernetes.io/serviceaccount/token"
	}
	var token []byte
	if tokenFile != "" {
		var err error
		if token, err = os.ReadFile(tokenFile); err != nil {
			return nil, "", fmt.Errorf("read the metrics token: %w", err)
		}
	}
	return &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: tlsConfig}}, strings.TrimSpace(string(token)), nil
}
