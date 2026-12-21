package app

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	crd "go.miloapis.com/milo/config/crd"
	"go.miloapis.com/milo/internal/apiserver/admission/plugin/accessowner"
	"go.miloapis.com/milo/internal/apiserver/admission/plugin/emailverification"
	"go.miloapis.com/milo/internal/apiserver/admission/plugin/namespace/lifecycle"
	"go.miloapis.com/milo/internal/apiserver/admission/plugin/projectsuspension"
	"go.miloapis.com/milo/internal/apiserver/storage/etcdshared"
	projectstorage "go.miloapis.com/milo/internal/apiserver/storage/project"
	"go.miloapis.com/milo/internal/apiserver/storage/storagemode"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextensionsclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apiserver/pkg/admission"
	genericapifilters "k8s.io/apiserver/pkg/endpoints/filters"
	"k8s.io/apiserver/pkg/registry/generic"
	genericapiserver "k8s.io/apiserver/pkg/server"
	"k8s.io/apiserver/pkg/storage/cacher/consistency"
	apiservercompat "k8s.io/apiserver/pkg/util/compatibility"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	"k8s.io/apiserver/pkg/util/notfoundhandler"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/rest"
	cliflag "k8s.io/component-base/cli/flag"
	"k8s.io/component-base/cli/globalflag"
	basecompatibility "k8s.io/component-base/compatibility"
	"k8s.io/component-base/logs"
	logsapi "k8s.io/component-base/logs/api/v1"
	_ "k8s.io/component-base/metrics/prometheus/workqueue"
	"k8s.io/component-base/term"
	"k8s.io/component-base/version"
	"k8s.io/component-base/version/verflag"
	"k8s.io/klog/v2"
	aggregatorapiserver "k8s.io/kube-aggregator/pkg/apiserver"

	// Register JSON logging format
	_ "k8s.io/component-base/logs/json/register"
	controlplaneapiserver "k8s.io/kubernetes/pkg/controlplane/apiserver"
	"k8s.io/kubernetes/pkg/controlplane/apiserver/options"

	admissionquota "go.miloapis.com/milo/pkg/quota/admission"
	"go.miloapis.com/milo/pkg/server/access"

	// Import features package to register Milo feature gates via init()
	_ "go.miloapis.com/milo/pkg/features"
)

func init() {
	utilruntime.Must(logsapi.AddFeatureGates(utilfeature.DefaultMutableFeatureGate))
	utilfeature.DefaultMutableFeatureGate.Set("LoggingBetaOptions=true")
	utilfeature.DefaultMutableFeatureGate.Set("RemoteRequestHeaderUID=true")
	// Adds a goroutine to every etcd watch, one per project watch cache, and only helps with conversion webhooks.
	utilfeature.DefaultMutableFeatureGate.Set("ConcurrentWatchObjectDecode=false")
	// Proxies only with --peer-ca-file, which Milo doesn't set, yet still keeps
	// peer leases in storage built straight from the etcd options, which
	// CockroachDB mode can't serve. Upstream locks the gate on some releases
	// after GA; by then Milo needs a way to supply its own lease storage.
	utilfeature.DefaultMutableFeatureGate.Set("UnknownVersionInteroperabilityProxy=false")
}

var (
	SystemNamespace                      string
	sessionsProviderURL                  string
	sessionsProviderCAFile               string
	sessionsProviderClientCert           string
	sessionsProviderClientKey            string
	providerTimeoutSeconds               int
	providerRetries                      int
	forwardExtras                        []string
	userIdentitiesProviderURL            string
	userIdentitiesProviderCAFile         string
	userIdentitiesProviderClientCert     string
	userIdentitiesProviderClientKey      string
	serviceAccountKeysProviderURL        string
	serviceAccountKeysProviderCAFile     string
	serviceAccountKeysProviderClientCert string
	serviceAccountKeysProviderClientKey  string
	passkeysProviderURL                  string
	passkeysProviderCAFile               string
	passkeysProviderClientCert           string
	passkeysProviderClientKey            string
	eventsProviderURL                    string
	eventsProviderCAFile                 string
	eventsProviderClientCert             string
	eventsProviderClientKey              string
	eventsProviderTimeoutSeconds         int
	eventsProviderRetries                int
	eventsForwardExtras                  []string
	sharedETCDClientPoolSize             int
	projectNamespaceBootstrapTimeout     time.Duration
	watchCacheConsistencyCheckPeriod     time.Duration
	projectStorageIdleTimeout            time.Duration
	claimCacheReadiness                  bool
	claimCacheReadinessBatch             int
)

// defaultWatchCacheConsistencyCheckPeriod is longer than upstream's 5 minutes because Milo keeps one watch cache per
// project per resource type, and each cache's check is a full LIST from etcd: at upstream's period the checks are
// nearly all of the server's etcd LISTs.
const defaultWatchCacheConsistencyCheckPeriod = time.Hour

// NewCommand creates a *cobra.Command object with default parameters
func NewCommand() *cobra.Command {
	return newCommand(NewOptions())
}

// newCommand builds the apiserver command around s, so tests can parse args
// through the real flag wiring and inspect the options it fills in.
func newCommand(s *options.Options) *cobra.Command {
	storage := newStorageOptions()
	var namedFlagSets cliflag.NamedFlagSets

	cmd := &cobra.Command{
		Use:   "apiserver",
		Short: "Extendable API server",
		Long:  `The Milo API server provides an extensible API platform.`,

		SilenceUsage: true,
		PersistentPreRunE: func(*cobra.Command, []string) error {
			rest.SetDefaultWarningHandler(rest.NoWarnings{})
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			verflag.PrintAndExitIfRequested()
			fs := cmd.Flags()

			if err := logsapi.ValidateAndApply(s.Logs, utilfeature.DefaultFeatureGate); err != nil {
				return err
			}
			cliflag.PrintFlags(fs)
			s.SystemNamespaces = []string{metav1.NamespaceSystem, metav1.NamespaceDefault, SystemNamespace}
			if err := storage.validate(); err != nil {
				return err
			}
			if storage.engine == storageEngineCockroachDB {
				// Nothing reads etcd when CockroachDB holds every resource.
				s.Etcd.SkipHealthEndpoints = true
			}

			completedOptions, err := s.Complete(cmd.Context(), []string{}, []net.IP{})
			if err != nil {
				return err
			}

			if errs := storage.withoutEtcdServersError(completedOptions.Validate()); len(errs) != 0 {
				return utilerrors.NewAggregate(errs)
			}

			utilfeature.DefaultMutableFeatureGate.AddMetrics()

			ctx := genericapiserver.SetupSignalContext()
			return run(ctx, completedOptions, storage)
		},
		Args: func(cmd *cobra.Command, args []string) error {
			for _, arg := range args {
				if len(arg) > 0 {
					return fmt.Errorf("%q does not take any arguments, got %q", cmd.CommandPath(), args)
				}
			}
			return nil
		},
	}

	s.GenericServerRunOptions.ComponentGlobalsRegistry = basecompatibility.NewComponentGlobalsRegistry()
	s.GenericServerRunOptions.ComponentGlobalsRegistry.ComponentGlobalsOrRegister(
		basecompatibility.DefaultKubeComponent, apiservercompat.DefaultBuildEffectiveVersion(), utilfeature.DefaultMutableFeatureGate)
	s.GenericServerRunOptions.AddUniversalFlags(namedFlagSets.FlagSet("generic"))
	s.Etcd.AddFlags(namedFlagSets.FlagSet("etcd"))
	s.SecureServing.AddFlags(namedFlagSets.FlagSet("secure serving"))
	s.Audit.AddFlags(namedFlagSets.FlagSet("auditing"))
	s.Features.AddFlags(namedFlagSets.FlagSet("features"))
	s.Authentication.AddFlags(namedFlagSets.FlagSet("authentication"))
	s.Authorization.AddFlags(namedFlagSets.FlagSet("authorization"))
	addAdmissionFlags(namedFlagSets.FlagSet("admission"), s)
	s.Metrics.AddFlags(namedFlagSets.FlagSet("metrics"))
	logsapi.AddFlags(s.Logs, namedFlagSets.FlagSet("logs"))
	s.Traces.AddFlags(namedFlagSets.FlagSet("traces"))

	miscfs := namedFlagSets.FlagSet("misc")
	miscfs.DurationVar(&s.EventTTL, "event-ttl", s.EventTTL,
		"Amount of time to retain events.")
	miscfs.StringVar(&s.ProxyClientCertFile, "proxy-client-cert-file", s.ProxyClientCertFile,
		"Client certificate used to prove the identity of the aggregator or kube-apiserver "+
			"when it must call out during a request. This includes proxying requests to a user "+
			"api-server and calling out to webhook admission plugins. It is expected that this "+
			"cert includes a signature from the CA in the --requestheader-client-ca-file flag. "+
			"That CA is published in the 'extension-apiserver-authentication' configmap in "+
			"the kube-system namespace. Components receiving calls from kube-aggregator should "+
			"use that CA to perform their half of the mutual TLS verification.")
	miscfs.StringVar(&s.ProxyClientKeyFile, "proxy-client-key-file", s.ProxyClientKeyFile,
		"Private key for the client certificate used to prove the identity of the aggregator or kube-apiserver "+
			"when it must call out during a request. This includes proxying requests to a user "+
			"api-server and calling out to webhook admission plugins.")

	storage.addFlags(namedFlagSets.FlagSet("storage"))

	verflag.AddFlags(namedFlagSets.FlagSet("global"))
	globalflag.AddGlobalFlags(namedFlagSets.FlagSet("global"), cmd.Name(), logs.SkipLoggingConfigurationFlags())

	fs := cmd.Flags()
	for _, f := range namedFlagSets.FlagSets {
		fs.AddFlagSet(f)
	}

	fs.StringVar(&s.ServiceAccountSigningKeyFile, "service-account-signing-key-file", s.ServiceAccountSigningKeyFile, ""+
		"Path to the file that contains the current private key of the service account token issuer. The issuer will sign issued ID tokens with this private key.")

	fs.StringVar(&s.ServiceAccountSigningEndpoint, "service-account-signing-endpoint", s.ServiceAccountSigningEndpoint, ""+
		"Path to socket where a external JWT signer is listening. This flag is mutually exclusive with --service-account-signing-key-file and --service-account-key-file. Requires enabling feature gate (ExternalServiceAccountTokenSigner)")

	fs.StringVar(&SystemNamespace, "system-namespace", "milo-system", "The namespace to use for system components and resources that are automatically created to run the system.")
	fs.StringVar(&sessionsProviderURL, "sessions-provider-url", "", "Direct provider base URL (e.g., https://zitadel-apiserver:8443)")
	fs.StringVar(&sessionsProviderCAFile, "sessions-provider-ca-file", "", "Path to CA file to validate provider TLS")
	fs.StringVar(&sessionsProviderClientCert, "sessions-provider-client-cert", "", "Client certificate for mTLS to provider")
	fs.StringVar(&sessionsProviderClientKey, "sessions-provider-client-key", "", "Client private key for mTLS to provider")
	fs.IntVar(&providerTimeoutSeconds, "provider-timeout", 3, "Provider request timeout in seconds")
	fs.IntVar(&providerRetries, "provider-retries", 2, "Provider request retries")
	fs.StringSliceVar(&forwardExtras, "forward-extras", []string{"iam.miloapis.com/parent-api-group", "iam.miloapis.com/parent-type", "iam.miloapis.com/parent-name"}, "User extras keys to forward during impersonation")
	fs.StringVar(&userIdentitiesProviderURL, "useridentities-provider-url", "", "Direct provider base URL for useridentities (e.g., https://zitadel-apiserver:8443)")
	fs.StringVar(&userIdentitiesProviderCAFile, "useridentities-provider-ca-file", "", "Path to CA file to validate useridentities provider TLS")
	fs.StringVar(&userIdentitiesProviderClientCert, "useridentities-provider-client-cert", "", "Client certificate for mTLS to useridentities provider")
	fs.StringVar(&userIdentitiesProviderClientKey, "useridentities-provider-client-key", "", "Client private key for mTLS to useridentities provider")
	fs.StringVar(&serviceAccountKeysProviderURL, "serviceaccountkeys-provider-url", "", "Direct provider base URL for serviceaccountkeys (e.g., https://zitadel-apiserver:8443)")
	fs.StringVar(&serviceAccountKeysProviderCAFile, "serviceaccountkeys-provider-ca-file", "", "Path to CA file to validate serviceaccountkeys provider TLS")
	fs.StringVar(&serviceAccountKeysProviderClientCert, "serviceaccountkeys-provider-client-cert", "", "Client certificate for mTLS to serviceaccountkeys provider")
	fs.StringVar(&serviceAccountKeysProviderClientKey, "serviceaccountkeys-provider-client-key", "", "Client private key for mTLS to serviceaccountkeys provider")
	fs.StringVar(&passkeysProviderURL, "passkeys-provider-url", "", "Direct provider base URL for passkeys and passkey registration links (e.g., https://zitadel-apiserver:8443)")
	fs.StringVar(&passkeysProviderCAFile, "passkeys-provider-ca-file", "", "Path to CA file to validate the passkeys and passkey registration links provider TLS")
	fs.StringVar(&passkeysProviderClientCert, "passkeys-provider-client-cert", "", "Client certificate for mTLS to the passkeys and passkey registration links provider")
	fs.StringVar(&passkeysProviderClientKey, "passkeys-provider-client-key", "", "Client private key for mTLS to the passkeys and passkey registration links provider")
	fs.StringVar(&eventsProviderURL, "events-provider-url", "", "Activity API server URL for events storage (e.g., https://activity-apiserver.activity-system.svc:443)")
	fs.StringVar(&eventsProviderCAFile, "events-provider-ca-file", "", "Path to CA file to validate Activity provider TLS")
	fs.StringVar(&eventsProviderClientCert, "events-provider-client-cert", "", "Client certificate for mTLS to Activity provider")
	fs.StringVar(&eventsProviderClientKey, "events-provider-client-key", "", "Client private key for mTLS to Activity provider")
	fs.IntVar(&eventsProviderTimeoutSeconds, "events-provider-timeout", 30, "Activity provider request timeout in seconds")
	fs.IntVar(&eventsProviderRetries, "events-provider-retries", 3, "Activity provider request retries")
	fs.StringSliceVar(&eventsForwardExtras, "events-forward-extras", []string{"iam.miloapis.com/parent-api-group", "iam.miloapis.com/parent-type", "iam.miloapis.com/parent-name"}, "User extras keys to forward to Activity for events")
	fs.IntVar(&sharedETCDClientPoolSize, "shared-etcd-client-pool-size", 32, "Number of etcd client connections opened per transport and round-robined across all project control plane watch caches. Higher values spread watch progress traffic across more gRPC streams at the cost of more connections. Minimum 1.")
	fs.DurationVar(&projectNamespaceBootstrapTimeout, "project-namespace-bootstrap-timeout", projectstorage.DefaultNamespaceBootstrapTimeout, "Maximum time to wait for the milo-system namespace to be ensured in a project control plane on first use. Requests for that project wait at most this long; other projects are never blocked.")
	fs.BoolVar(&claimCacheReadiness, "quota-claim-cache-readiness", true, "Hold a starting server out of traffic until every Project's ResourceClaim storage serves, within --storage-initialization-timeout. Quota admission waits for a claim on a watch through this server, so a cold claim cache refuses it. Off: the server goes ready with those caches cold.")
	fs.IntVar(&claimCacheReadinessBatch, "quota-claim-cache-readiness-batch", 50, "Project ResourceClaim storages built per readiness check at the server's start; the check runs every 100 ms. Minimum 1.")
	fs.DurationVar(&projectStorageIdleTimeout, "project-storage-idle-timeout", projectstorage.DefaultChildIdleTimeout, "How long a project control plane's storage of one resource, a watch cache with its own etcd watch, is kept with no request and no open watch. The next request builds it again; until its cache serves, a watch on it gets 'storage is (re)initializing' with a retry. Storages that a readiness check waits for at start are kept. 0 keeps every storage until its Project is gone; otherwise at least 1m.")
	fs.DurationVar(&watchCacheConsistencyCheckPeriod, "watch-cache-consistency-check-period", defaultWatchCacheConsistencyCheckPeriod, "How often each watch cache compares itself with etcd when the DetectCacheInconsistency feature gate is on, with up to half again as jitter. Each check lists the cache's resource from etcd. Must be positive.")

	cols, _, _ := term.TerminalSize(cmd.OutOrStdout())
	cliflag.SetUsageAndHelpFunc(cmd, namedFlagSets, cols)

	return cmd
}

// addAdmissionFlags registers --admission-control-config-file. The
// configuration file reaches every plugin in the chain, so the webhook plugins
// can read a kubeconfig with client credentials for each webhook.
//
// Only the file flag is registered. s.Admission.GenericAdmission.AddFlags
// would also add --enable-admission-plugins and --disable-admission-plugins,
// and one extra arg could then turn off quota, project suspension or webhook
// enforcement without failing startup. The plugin set stays fixed by
// NewOptions.
func addAdmissionFlags(fs *pflag.FlagSet, s *options.Options) {
	fs.StringVar(&s.Admission.GenericAdmission.ConfigFile, "admission-control-config-file",
		s.Admission.GenericAdmission.ConfigFile, "File with admission control configuration.")
}

func NewOptions() *options.Options {
	s := options.NewOptions()

	if s.Admission.GenericAdmission.Plugins == nil {
		s.Admission.GenericAdmission.Plugins = admission.NewPlugins()
	}

	admissionquota.Register(s.Admission.GenericAdmission.Plugins)
	projectsuspension.Register(s.Admission.GenericAdmission.Plugins)
	// No AddReadyzChecks counterpart: this plugin holds no cache and makes no
	// API calls, so it has nothing to be ready for.
	emailverification.Register(s.Admission.GenericAdmission.Plugins)
	accessowner.Register(s.Admission.GenericAdmission.Plugins)

	s.Admission.GenericAdmission.RecommendedPluginOrder = GetMiloOrderedPlugins()

	s.Admission.GenericAdmission.DefaultOffPlugins = DefaultOffAdmissionPlugins()

	lifecycle.Register(s.Admission.GenericAdmission.Plugins)

	s.Admission.GenericAdmission.RecommendedPluginOrder =
		append(s.Admission.GenericAdmission.RecommendedPluginOrder, lifecycle.PluginName)
	s.Admission.GenericAdmission.EnablePlugins = append(s.Admission.GenericAdmission.EnablePlugins, lifecycle.PluginName)

	wd, _ := os.Getwd()
	s.SecureServing.ServerCert.CertDirectory = filepath.Join(wd, ".sample-minimal-controlplane")

	s.Authentication.ServiceAccounts.OptionalTokenGetter = genericTokenGetter
	s.ServiceAccountIssuer = &jwtTokenGenerator{}

	return s
}

// applyStorageFlags applies the storage flags that act through process-wide settings. It must run before any storage
// is built: each watch cache reads the consistency check period when its checker starts.
func applyStorageFlags() error {
	if watchCacheConsistencyCheckPeriod <= 0 {
		return fmt.Errorf("--watch-cache-consistency-check-period must be positive, got %s", watchCacheConsistencyCheckPeriod)
	}
	consistency.CheckPeriod = watchCacheConsistencyCheckPeriod
	klog.InfoS("Watch cache consistency check period configured", "period", watchCacheConsistencyCheckPeriod)

	etcdshared.SetSharedClientPoolSize(sharedETCDClientPoolSize)
	klog.InfoS("Shared etcd client pool configured", "size", sharedETCDClientPoolSize)
	return nil
}

// checkProjectStorageIdleTimeout refuses, at the server's start, an idle time the project storage cannot take.
func checkProjectStorageIdleTimeout(d time.Duration) error {
	if err := projectstorage.CheckChildIdleTimeout(d); err != nil {
		return fmt.Errorf("--project-storage-idle-timeout: %w", err)
	}
	return nil
}

// run runs the API server, keeping its resources where storageConfig says.
func run(ctx context.Context, opts options.CompletedOptions, storageConfig storageOptions) error {
	klog.Infof("Version: %+v", version.Get())
	encryptionConfig, err := storagemode.EncryptionConfigHash(opts.Etcd.EncryptionProviderConfigFilepath, opts.Etcd.EncryptionProviderConfigAutomaticReload)
	if err != nil {
		return err
	}
	storagemode.SetServerInfo(storagemode.ServerInfo{
		Version:               version.Get().GitVersion,
		EtcdPrefix:            opts.Etcd.StorageConfig.Prefix,
		Storage:               storageConfig.engine,
		Migration:             storageConfig.migration,
		ShutdownDelay:         opts.GenericServerRunOptions.ShutdownDelayDuration,
		WatchTerminationGrace: opts.GenericServerRunOptions.ShutdownWatchTerminationGracePeriod,
		EncryptionConfig:      encryptionConfig,
	})

	klog.InfoS("Golang settings", "GOGC", os.Getenv("GOGC"), "GOMAXPROCS", os.Getenv("GOMAXPROCS"), "GOTRACEBACK", os.Getenv("GOTRACEBACK"))

	if err := applyStorageFlags(); err != nil {
		return err
	}
	if err := checkProjectStorageIdleTimeout(projectStorageIdleTimeout); err != nil {
		return err
	}
	klog.InfoS("Project storage idle timeout configured", "timeout", projectStorageIdleTimeout)

	guard := storageConfig.storageGuard()
	storage, closeStorage, storageCheck, err := storageConfig.open(ctx, guard)
	if err != nil {
		return err
	}
	defer closeStorage()
	if guard != nil && storageConfig.engine != storageEngineCockroachDB {
		if err := reportEtcdIdentity(ctx, guard, opts.Etcd.StorageConfig.Transport, opts.Etcd.StorageConfig.Prefix); err != nil {
			return err
		}
	}

	config, err := NewConfig(opts, guard)
	if err != nil {
		return err
	}
	config.Storage = storage
	if err := storageConfig.followStorageMigration(ctx, config.StorageGuard); err != nil {
		return err
	}
	// APIServices are the aggregator's own kind and every project shares
	// them, so no project child is ever built and the drain and idle time go unused.
	config.Aggregator.GenericConfig.RESTOptionsGetter = projectstorage.WithProjectAwareDecorator(
		config.Aggregator.GenericConfig.RESTOptionsGetter, config.ProjectStates,
		2*config.Aggregator.GenericConfig.RequestTimeout, 0, projectStorageOptions(config.Storage, config.StorageGuard)...)
	if storage != nil {
		// The aggregator heads the server chain and answers /readyz. Its config
		// is a copy taken in NewConfig, so a check added to the control plane's
		// config now would never be served.
		config.Aggregator.GenericConfig.AddReadyzChecks(storageCheck)
	}
	if guard != nil {
		config.Aggregator.GenericConfig.AddReadyzChecks(guard.StorageCheck())
	}

	config.ExtraConfig.SessionsProvider.URL = sessionsProviderURL
	config.ExtraConfig.SessionsProvider.CAFile = sessionsProviderCAFile
	config.ExtraConfig.SessionsProvider.ClientCertFile = sessionsProviderClientCert
	config.ExtraConfig.SessionsProvider.ClientKeyFile = sessionsProviderClientKey
	config.ExtraConfig.SessionsProvider.TimeoutSeconds = providerTimeoutSeconds
	config.ExtraConfig.SessionsProvider.Retries = providerRetries
	config.ExtraConfig.SessionsProvider.ForwardExtras = forwardExtras

	config.ExtraConfig.UserIdentitiesProvider.URL = userIdentitiesProviderURL
	config.ExtraConfig.UserIdentitiesProvider.CAFile = userIdentitiesProviderCAFile
	config.ExtraConfig.UserIdentitiesProvider.ClientCertFile = userIdentitiesProviderClientCert
	config.ExtraConfig.UserIdentitiesProvider.ClientKeyFile = userIdentitiesProviderClientKey
	config.ExtraConfig.UserIdentitiesProvider.TimeoutSeconds = providerTimeoutSeconds
	config.ExtraConfig.UserIdentitiesProvider.Retries = providerRetries
	config.ExtraConfig.UserIdentitiesProvider.ForwardExtras = forwardExtras

	config.ExtraConfig.ServiceAccountKeysProvider.URL = serviceAccountKeysProviderURL
	config.ExtraConfig.ServiceAccountKeysProvider.CAFile = serviceAccountKeysProviderCAFile
	config.ExtraConfig.ServiceAccountKeysProvider.ClientCertFile = serviceAccountKeysProviderClientCert
	config.ExtraConfig.ServiceAccountKeysProvider.ClientKeyFile = serviceAccountKeysProviderClientKey
	config.ExtraConfig.ServiceAccountKeysProvider.TimeoutSeconds = providerTimeoutSeconds
	config.ExtraConfig.ServiceAccountKeysProvider.Retries = providerRetries
	config.ExtraConfig.ServiceAccountKeysProvider.ForwardExtras = forwardExtras

	config.ExtraConfig.PasskeysProvider.URL = passkeysProviderURL
	config.ExtraConfig.PasskeysProvider.CAFile = passkeysProviderCAFile
	config.ExtraConfig.PasskeysProvider.ClientCertFile = passkeysProviderClientCert
	config.ExtraConfig.PasskeysProvider.ClientKeyFile = passkeysProviderClientKey
	config.ExtraConfig.PasskeysProvider.TimeoutSeconds = providerTimeoutSeconds
	config.ExtraConfig.PasskeysProvider.Retries = providerRetries
	config.ExtraConfig.PasskeysProvider.ForwardExtras = forwardExtras

	config.ExtraConfig.EventsProvider.URL = eventsProviderURL
	config.ExtraConfig.EventsProvider.CAFile = eventsProviderCAFile
	config.ExtraConfig.EventsProvider.ClientCertFile = eventsProviderClientCert
	config.ExtraConfig.EventsProvider.ClientKeyFile = eventsProviderClientKey
	config.ExtraConfig.EventsProvider.TimeoutSeconds = eventsProviderTimeoutSeconds
	config.ExtraConfig.EventsProvider.Retries = eventsProviderRetries
	config.ExtraConfig.EventsProvider.ForwardExtras = eventsForwardExtras

	completed, err := config.Complete()
	if err != nil {
		return err
	}

	server, err := CreateServerChain(completed)
	if err != nil {
		return err
	}

	prepared, err := server.PrepareRun()
	if err != nil {
		return err
	}

	return prepared.Run(ctx)
}

// projectStorageOptions are the project-aware storage's options for storage,
// nil for etcd, and guard, nil when the server follows no StorageMigration.
func projectStorageOptions(storage generic.StorageDecorator, guard *storagemode.Guard) []projectstorage.Option {
	var opts []projectstorage.Option
	if guard != nil {
		opts = append(opts, projectstorage.WithStorageWrapper(guard.Decorate))
	}
	if storage != nil {
		opts = append(opts, projectstorage.WithStorage(storage))
	}
	return opts
}

// childDrain is how long a removed child storage, its Project gone or the storage idle, serves the requests that
// picked it before its storage stops: twice the request timeout, apiextensions' bound for the requests on a CRD storage it tears down
// (k8s.io/apiextensions-apiserver v0.37.1, pkg/apiserver/customresource_handler.go lines 565-583).
func childDrain(config CompletedConfig) time.Duration {
	return 2 * config.ControlPlane.Generic.RequestTimeout
}

// childIdleTimeout frees idle etcd caches. Other storages have no cache, so their children stay.
func childIdleTimeout(config CompletedConfig) time.Duration {
	if config.Storage != nil {
		return 0
	}
	return projectStorageIdleTimeout
}

// makeExtensionsProjectAware wraps both of apiextensions' RESTOptions getters with project-aware storage.
func makeExtensionsProjectAware(config CompletedConfig, bootstrapper *projectstorage.NamespaceBootstrapper, opts ...projectstorage.Option) {
	ext := config.APIExtensions
	ext.GenericConfig.RESTOptionsGetter = projectstorage.WithProjectAwareDecoratorAndBootstrapper(
		ext.GenericConfig.RESTOptionsGetter, config.ProjectStates, bootstrapper, childDrain(config), childIdleTimeout(config), opts...)
	ext.ExtraConfig.CRDRESTOptionsGetter = projectstorage.WithProjectAwareDecoratorAndBootstrapper(
		ext.ExtraConfig.CRDRESTOptionsGetter, config.ProjectStates, bootstrapper, childDrain(config), childIdleTimeout(config), opts...)
}

// CreateServerChain creates the apiservers connected via delegation
func CreateServerChain(config CompletedConfig) (*aggregatorapiserver.APIAggregator, error) {
	notFoundHandler := notfoundhandler.New(config.ControlPlane.Generic.Serializer, genericapifilters.NoMuxAndDiscoveryIncompleteKey)

	bootstrapper := projectstorage.NewNamespaceBootstrapper(config.ControlPlane.Generic.LoopbackClientConfig, projectNamespaceBootstrapTimeout)

	storageOpts := projectStorageOptions(config.Storage, config.StorageGuard)
	makeExtensionsProjectAware(config, bootstrapper, storageOpts...)

	apiExtensionsServer, err := config.APIExtensions.New(genericapiserver.NewEmptyDelegateWithCustomHandler(notFoundHandler))
	if err != nil {
		return nil, fmt.Errorf("failed to create apiextensions-apiserver: %w", err)
	}
	crdAPIEnabled := config.APIExtensions.GenericConfig.MergedResourceConfig.ResourceEnabled(apiextensionsv1.SchemeGroupVersion.WithResource("customresourcedefinitions"))

	// Populate the discovery context registry from CRD annotations. The
	// apiextensions informer factory is shared across the apiserver, so we
	// reuse it rather than spinning up a parallel informer.
	reg := config.DiscoveryRegistry
	informers := apiExtensionsServer.Informers
	// Access rules read the same CRD cache the CRD handler serves custom
	// resources from, and check it keeps up with storage.
	accessRules := config.AccessRules
	if err := accessRules.Attach(informers); err != nil {
		return nil, fmt.Errorf("failed to attach access rules: %w", err)
	}
	crdMetadata, err := metadata.NewForConfig(rest.CopyConfig(config.ControlPlane.Generic.LoopbackClientConfig))
	if err != nil {
		return nil, fmt.Errorf("failed to create access rule staleness client: %w", err)
	}
	apiExtensionsServer.GenericAPIServer.AddPostStartHookOrDie("milo-access-rules", func(hookCtx genericapiserver.PostStartHookContext) error {
		go accessRules.Run(hookCtx, crdVersions(crdMetadata), accessRulesCheckInterval, accessRulesCheckGrace)
		return nil
	})
	apiExtensionsServer.GenericAPIServer.AddPostStartHookOrDie("milo-discovery-context-registry", func(hookCtx genericapiserver.PostStartHookContext) error {
		go func() {
			if err := reg.Run(hookCtx, informers); err != nil {
				klog.ErrorS(err, "discovery context registry stopped")
			}
		}()
		return nil
	})

	nativeAPIs, err := config.ControlPlane.New("datum-apiserver", apiExtensionsServer.GenericAPIServer)
	if err != nil {
		return nil, fmt.Errorf("failed to create datum controlplane apiserver: %w", err)
	}
	registerClaimCacheReadiness(nativeAPIs.GenericAPIServer.StorageReadinessHook, config)

	nativeAPIs.GenericAPIServer.AddPostStartHookOrDie("milo-discovery-policy-registry", func(hookCtx genericapiserver.PostStartHookContext) error {
		go func() {
			if err := reg.RunPolicyInformer(hookCtx, config.ControlPlane.Generic.LoopbackClientConfig); err != nil {
				klog.ErrorS(err, "discovery policy registry stopped")
			}
		}()
		return nil
	})

	client, err := kubernetes.NewForConfig(config.ControlPlane.Generic.LoopbackClientConfig)
	if err != nil {
		return nil, err
	}
	storageProviders, err := config.GenericStorageProviders(client.Discovery())
	if err != nil {
		return nil, fmt.Errorf("failed to create storage providers: %w", err)
	}

	wrapped := make([]controlplaneapiserver.RESTStorageProvider, 0, len(storageProviders))
	for _, p := range storageProviders {
		wrapped = append(wrapped, projectstorage.WrapProvider(p, config.ProjectStates, childDrain(config), childIdleTimeout(config), storageOpts...))
	}

	if err := nativeAPIs.InstallAPIs(wrapped...); err != nil {
		return nil, fmt.Errorf("failed to install APIs: %w", err)
	}

	aggregatorServer, err := controlplaneapiserver.CreateAggregatorServer(
		config.Aggregator,
		nativeAPIs.GenericAPIServer,
		apiExtensionsServer.Informers.Apiextensions().V1().CustomResourceDefinitions(),
		crdAPIEnabled,
		controlplaneapiserver.DefaultGenericAPIServicePriorities(),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create kube-aggregator: %w", err)
	}

	return aggregatorServer, nil
}

// bootstrapCRDsHook installs all embedded CRDs into the cluster as a post-start hook
func bootstrapCRDsHook(hookCtx genericapiserver.PostStartHookContext, loopbackConfig *rest.Config) error {
	logger := klog.FromContext(hookCtx).WithName("bootstrap-crds")

	extClient, err := apiextensionsclient.NewForConfig(loopbackConfig)
	if err != nil {
		return fmt.Errorf("failed to create apiextensions client: %w", err)
	}

	logger.Info("Starting CRD bootstrap from embedded filesystem")

	err = wait.PollUntilContextCancel(hookCtx, time.Second, true, func(ctx context.Context) (bool, error) {
		if err := crd.Bootstrap(ctx, extClient); err != nil {
			logger.Error(err, "failed to bootstrap CRDs, retrying")
			return false, nil
		}
		return true, nil
	})

	if err != nil {
		logger.Error(err, "failed to bootstrap CRDs")
		return nil
	}

	logger.Info("CRD bootstrap completed successfully")
	return nil
}

// claimsGVR is the resource quota admission waits on, through loopback.
var claimsGVR = schema.GroupVersionResource{Group: "quota.miloapis.com", Version: "v1alpha1", Resource: "resourceclaims"}

// registerClaimCacheReadiness holds the starting server out of traffic, through
// the server's storage readiness hook, until every Project's claim storage
// serves: a claim wait watches its claim through this server, so a cold claim
// cache refuses it.
func registerClaimCacheReadiness(hook projectstorage.ReadinessRegistrar, config CompletedConfig) {
	check := projectstorage.NewChildrenReadiness(claimsGVR.GroupResource(), config.ProjectStates,
		rootList(config.ControlPlane.Generic.LoopbackClientConfig, claimsGVR), max(1, claimCacheReadinessBatch))
	projectstorage.RegisterChildrenReadiness(hook, claimCacheReadiness,
		metav1.GroupVersionResource{Group: claimsGVR.Group, Version: claimsGVR.Version, Resource: claimsGVR.Resource}, check)
}

// rootListTimeout bounds the root list: the readiness check runs under the
// storage readiness hook's lock, and a list that hung there would hold every
// registered check. The check asks again at most once a second.
const rootListTimeout = 5 * time.Second

// rootList lists gvr on the root through loopback: the request that makes
// apiextensions build a definition's storage. It answers 404 until the
// definition is served.
func rootList(cfg *rest.Config, gvr schema.GroupVersionResource) func() error {
	return func() error {
		client, err := dynamic.NewForConfig(cfg)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), rootListTimeout)
		defer cancel()
		_, err = client.Resource(gvr).List(ctx, metav1.ListOptions{Limit: 1})
		return err
	}
}

// How often the access rules compare the CRD cache with storage, and how long
// a difference may last before the rules count as stale. A CRD change
// normally reaches the cache within a second.
const (
	accessRulesCheckInterval = 30 * time.Second
	accessRulesCheckGrace    = 10 * time.Second
)

// crdVersions lists the resource version of every CRD in storage.
func crdVersions(client metadata.Interface) access.ListCRDVersions {
	return func(ctx context.Context) (map[string]string, error) {
		list, err := client.Resource(apiextensionsv1.SchemeGroupVersion.WithResource("customresourcedefinitions")).
			List(ctx, metav1.ListOptions{})
		if err != nil {
			return nil, err
		}
		versions := make(map[string]string, len(list.Items))
		for _, item := range list.Items {
			versions[item.Name] = item.ResourceVersion
		}
		return versions, nil
	}
}
