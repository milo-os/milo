package app

import (
	"fmt"
	"net/http"
	"slices"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	semconv "go.opentelemetry.io/otel/semconv/v1.17.0"
	"go.opentelemetry.io/otel/trace"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apiextensionsapiserver "k8s.io/apiextensions-apiserver/pkg/apiserver"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/apiserver/pkg/endpoints/filterlatency"
	genericapifilters "k8s.io/apiserver/pkg/endpoints/filters"
	impersonationfilters "k8s.io/apiserver/pkg/endpoints/filters/impersonation"
	"k8s.io/apiserver/pkg/endpoints/request"
	genericfeatures "k8s.io/apiserver/pkg/features"
	"k8s.io/apiserver/pkg/server"
	genericfilters "k8s.io/apiserver/pkg/server/filters"
	"k8s.io/apiserver/pkg/server/healthz"
	"k8s.io/apiserver/pkg/server/routine"
	apiservercompat "k8s.io/apiserver/pkg/util/compatibility"
	flowcontrolrequest "k8s.io/apiserver/pkg/util/flowcontrol/request"
	"k8s.io/apiserver/pkg/util/webhook"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/component-base/tracing"
	"k8s.io/klog/v2"
	aggregatorapiserver "k8s.io/kube-aggregator/pkg/apiserver"
	aggregatorscheme "k8s.io/kube-aggregator/pkg/apiserver/scheme"
	"k8s.io/kubernetes/pkg/api/legacyscheme"
	"k8s.io/kubernetes/pkg/controlplane"
	controlplaneapiserver "k8s.io/kubernetes/pkg/controlplane/apiserver"
	"k8s.io/kubernetes/pkg/controlplane/apiserver/options"
	generatedopenapi "k8s.io/kubernetes/pkg/generated/openapi"
	admissionregistrationrest "k8s.io/kubernetes/pkg/registry/admissionregistration/rest"
	apiserverinternalrest "k8s.io/kubernetes/pkg/registry/apiserverinternal/rest"
	authenticationrest "k8s.io/kubernetes/pkg/registry/authentication/rest"
	authorizationrest "k8s.io/kubernetes/pkg/registry/authorization/rest"
	coordinationrest "k8s.io/kubernetes/pkg/registry/coordination/rest"
	discoveryrest "k8s.io/kubernetes/pkg/registry/discovery/rest"
	flowcontrolrest "k8s.io/kubernetes/pkg/registry/flowcontrol/rest"
	rbacrest "k8s.io/kubernetes/pkg/registry/rbac/rest"
	svmrest "k8s.io/kubernetes/pkg/registry/storagemigration/rest"

	"go.miloapis.com/milo/internal/apiserver/admission/initializer"
	"go.miloapis.com/milo/internal/apiserver/certidentity"
	eventsbackend "go.miloapis.com/milo/internal/apiserver/events"
	passkeyregistrationlinksbackend "go.miloapis.com/milo/internal/apiserver/identity/passkeyregistrationlinks"
	passkeysbackend "go.miloapis.com/milo/internal/apiserver/identity/passkeys"
	serviceaccountkeysbackend "go.miloapis.com/milo/internal/apiserver/identity/serviceaccountkeys"
	sessionsbackend "go.miloapis.com/milo/internal/apiserver/identity/sessions"
	useridentitiesbackend "go.miloapis.com/milo/internal/apiserver/identity/useridentities"
	"go.miloapis.com/milo/internal/apiserver/projectstate"
	identitystorage "go.miloapis.com/milo/internal/apiserver/storage/identity"
	"go.miloapis.com/milo/internal/apiserver/storage/storagemode"
	discoveryapi "go.miloapis.com/milo/pkg/apis/discovery"
	identityapi "go.miloapis.com/milo/pkg/apis/identity"
	identityopenapi "go.miloapis.com/milo/pkg/apis/identity/v1alpha1"
	quotaapi "go.miloapis.com/milo/pkg/apis/quota"
	"go.miloapis.com/milo/pkg/features"
	admissionquota "go.miloapis.com/milo/pkg/quota/admission"
	"go.miloapis.com/milo/pkg/server/access"
	discoveryctx "go.miloapis.com/milo/pkg/server/discovery"
	datumfilters "go.miloapis.com/milo/pkg/server/filters"
	generic "k8s.io/apiserver/pkg/registry/generic"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	openapicommon "k8s.io/kube-openapi/pkg/common"
)

type Config struct {
	Options options.CompletedOptions

	Aggregator    *aggregatorapiserver.Config
	ControlPlane  *controlplaneapiserver.Config
	APIExtensions *apiextensionsapiserver.Config

	// DiscoveryRegistry is the shared parent-context registry read by the
	// unserved-request counter and the discovery filter. Created in NewConfig
	// whatever the gates say, populated from CRDs and policies by post-start
	// hooks in CreateServerChain.
	DiscoveryRegistry *discoveryctx.Registry

	// AccessRules are the owner and hidden-field rules CRDs declare with
	// annotations. Created in NewConfig, populated from CRDs by a post-start
	// hook in CreateServerChain, and enforced by the handler chain.
	AccessRules *access.Rules

	// ProjectStates is the server's one view of Projects. Created in
	// NewConfig, injected into admission plugins, started by a post-start
	// hook, and read by the project namespace bootstrap.
	ProjectStates *projectstate.Cache

	// Storage builds the storage of every resource when set. Nil keeps etcd
	// behind the shared watch cache.
	Storage generic.StorageDecorator

	// StorageGuard makes every resource's storage read-only while it is. It
	// is nil unless the server follows a StorageMigration.
	StorageGuard *storagemode.Guard

	ExtraConfig
}

type ExtraConfig struct {
	SessionsProvider           SessionsProviderConfig
	UserIdentitiesProvider     UserIdentitiesProviderConfig
	ServiceAccountKeysProvider ServiceAccountKeysProviderConfig
	PasskeysProvider           PasskeysProviderConfig
	EventsProvider             EventsProviderConfig
}

// SessionsProviderConfig groups configuration for the sessions backend provider
type SessionsProviderConfig struct {
	URL            string
	CAFile         string
	ClientCertFile string
	ClientKeyFile  string
	TimeoutSeconds int
	Retries        int
	ForwardExtras  []string
}

// UserIdentitiesProviderConfig groups configuration for the useridentities backend provider
type UserIdentitiesProviderConfig struct {
	URL            string
	CAFile         string
	ClientCertFile string
	ClientKeyFile  string
	TimeoutSeconds int
	Retries        int
	ForwardExtras  []string
}

// EventsProviderConfig groups configuration for the events backend provider
type EventsProviderConfig struct {
	URL            string
	CAFile         string
	ClientCertFile string
	ClientKeyFile  string
	TimeoutSeconds int
	Retries        int
	ForwardExtras  []string
}

// ServiceAccountKeysProviderConfig groups configuration for the serviceaccountkeys backend provider
type ServiceAccountKeysProviderConfig struct {
	URL            string
	CAFile         string
	ClientCertFile string
	ClientKeyFile  string
	TimeoutSeconds int
	Retries        int
	ForwardExtras  []string
}

// PasskeysProviderConfig groups configuration for the passkeys backend provider
type PasskeysProviderConfig struct {
	URL            string
	CAFile         string
	ClientCertFile string
	ClientKeyFile  string
	TimeoutSeconds int
	Retries        int
	ForwardExtras  []string
}

type completedConfig struct {
	Options options.CompletedOptions

	Aggregator    aggregatorapiserver.CompletedConfig
	ControlPlane  controlplaneapiserver.CompletedConfig
	APIExtensions apiextensionsapiserver.CompletedConfig

	DiscoveryRegistry *discoveryctx.Registry

	AccessRules *access.Rules

	ProjectStates *projectstate.Cache

	Storage      generic.StorageDecorator
	StorageGuard *storagemode.Guard

	ExtraConfig
}

type CompletedConfig struct {
	// Embed a private pointer that cannot be instantiated outside of this package.
	*completedConfig
}

func (c *CompletedConfig) GenericStorageProviders(discovery discovery.DiscoveryInterface) ([]controlplaneapiserver.RESTStorageProvider, error) {
	// Initialize shared events backend if EventsProxy is enabled
	// This is done once and shared between core/v1 and events.k8s.io/v1 providers
	var eventsBackend *eventsbackend.DynamicProvider
	if utilfeature.DefaultFeatureGate.Enabled(features.EventsProxy) {
		backend, err := c.initEventsBackend()
		if err != nil {
			return nil, err
		}
		eventsBackend = backend
	}

	coreProvider := c.buildCoreProvider(eventsBackend)

	providers := []controlplaneapiserver.RESTStorageProvider{
		coreProvider,
		apiserverinternalrest.StorageProvider{},
		authenticationrest.RESTStorageProvider{Authenticator: c.ControlPlane.Generic.Authentication.Authenticator, APIAudiences: c.ControlPlane.Generic.Authentication.APIAudiences},
		authorizationrest.RESTStorageProvider{Authorizer: c.ControlPlane.Generic.Authorization.Authorizer, RuleResolver: c.ControlPlane.Generic.RuleResolver},
		coordinationrest.RESTStorageProvider{},
		rbacrest.RESTStorageProvider{Authorizer: c.ControlPlane.Generic.Authorization.Authorizer},
		svmrest.RESTStorageProvider{},
		flowcontrolrest.RESTStorageProvider{InformerFactory: c.ControlPlane.Generic.SharedInformerFactory},
		admissionregistrationrest.RESTStorageProvider{Authorizer: c.ControlPlane.Generic.Authorization.Authorizer, DiscoveryClient: discovery},
		discoveryrest.StorageProvider{},
	}

	providers = append(providers, newIdentityStorageProvider(c))

	if utilfeature.DefaultFeatureGate.Enabled(features.EventsProxy) {
		providers = append(providers, newEventsV1StorageProvider(eventsBackend))
	}

	return providers, nil
}

func newIdentityStorageProvider(c *CompletedConfig) controlplaneapiserver.RESTStorageProvider {
	provider := identitystorage.StorageProvider{}

	if utilfeature.DefaultFeatureGate.Enabled(features.Sessions) {
		allow := make(map[string]struct{}, len(c.ExtraConfig.SessionsProvider.ForwardExtras))
		for _, k := range c.ExtraConfig.SessionsProvider.ForwardExtras {
			allow[k] = struct{}{}
		}
		cfg := sessionsbackend.Config{
			BaseConfig:     c.ControlPlane.Generic.LoopbackClientConfig,
			ProviderURL:    c.ExtraConfig.SessionsProvider.URL,
			CAFile:         c.ExtraConfig.SessionsProvider.CAFile,
			ClientCertFile: c.ExtraConfig.SessionsProvider.ClientCertFile,
			ClientKeyFile:  c.ExtraConfig.SessionsProvider.ClientKeyFile,
			Timeout:        time.Duration(c.ExtraConfig.SessionsProvider.TimeoutSeconds) * time.Second,
			Retries:        c.ExtraConfig.SessionsProvider.Retries,
			ExtrasAllow:    allow,
		}
		backend, err := sessionsbackend.NewDynamicProvider(cfg)
		if err != nil {
			klog.ErrorS(err, "Sessions disabled: provider not configured")
		} else {
			provider.Sessions = backend
		}
	}

	if utilfeature.DefaultFeatureGate.Enabled(features.UserIdentities) {
		allow := make(map[string]struct{}, len(c.ExtraConfig.UserIdentitiesProvider.ForwardExtras))
		for _, k := range c.ExtraConfig.UserIdentitiesProvider.ForwardExtras {
			allow[k] = struct{}{}
		}
		cfg := useridentitiesbackend.Config{
			BaseConfig:     c.ControlPlane.Generic.LoopbackClientConfig,
			ProviderURL:    c.ExtraConfig.UserIdentitiesProvider.URL,
			CAFile:         c.ExtraConfig.UserIdentitiesProvider.CAFile,
			ClientCertFile: c.ExtraConfig.UserIdentitiesProvider.ClientCertFile,
			ClientKeyFile:  c.ExtraConfig.UserIdentitiesProvider.ClientKeyFile,
			Timeout:        time.Duration(c.ExtraConfig.UserIdentitiesProvider.TimeoutSeconds) * time.Second,
			Retries:        c.ExtraConfig.UserIdentitiesProvider.Retries,
			ExtrasAllow:    allow,
		}
		backend, err := useridentitiesbackend.NewDynamicProvider(cfg)
		if err != nil {
			klog.ErrorS(err, "User identities disabled: provider not configured")
		} else {
			provider.UserIdentities = backend
		}
	}

	if utilfeature.DefaultFeatureGate.Enabled(features.ServiceAccountKeys) {
		allow := make(map[string]struct{}, len(c.ExtraConfig.ServiceAccountKeysProvider.ForwardExtras))
		for _, k := range c.ExtraConfig.ServiceAccountKeysProvider.ForwardExtras {
			allow[k] = struct{}{}
		}
		cfg := serviceaccountkeysbackend.Config{
			BaseConfig:     c.ControlPlane.Generic.LoopbackClientConfig,
			ProviderURL:    c.ExtraConfig.ServiceAccountKeysProvider.URL,
			CAFile:         c.ExtraConfig.ServiceAccountKeysProvider.CAFile,
			ClientCertFile: c.ExtraConfig.ServiceAccountKeysProvider.ClientCertFile,
			ClientKeyFile:  c.ExtraConfig.ServiceAccountKeysProvider.ClientKeyFile,
			Timeout:        time.Duration(c.ExtraConfig.ServiceAccountKeysProvider.TimeoutSeconds) * time.Second,
			Retries:        c.ExtraConfig.ServiceAccountKeysProvider.Retries,
			ExtrasAllow:    allow,
		}
		backend, err := serviceaccountkeysbackend.NewDynamicProvider(cfg)
		if err != nil {
			klog.ErrorS(err, "Service account keys disabled: provider not configured")
		} else {
			provider.ServiceAccountKeys = backend
		}
	}

	if utilfeature.DefaultFeatureGate.Enabled(features.Passkeys) {
		allow := make(map[string]struct{}, len(c.ExtraConfig.PasskeysProvider.ForwardExtras))
		for _, k := range c.ExtraConfig.PasskeysProvider.ForwardExtras {
			allow[k] = struct{}{}
		}
		cfg := passkeysbackend.Config{
			BaseConfig:     c.ControlPlane.Generic.LoopbackClientConfig,
			ProviderURL:    c.ExtraConfig.PasskeysProvider.URL,
			CAFile:         c.ExtraConfig.PasskeysProvider.CAFile,
			ClientCertFile: c.ExtraConfig.PasskeysProvider.ClientCertFile,
			ClientKeyFile:  c.ExtraConfig.PasskeysProvider.ClientKeyFile,
			Timeout:        time.Duration(c.ExtraConfig.PasskeysProvider.TimeoutSeconds) * time.Second,
			Retries:        c.ExtraConfig.PasskeysProvider.Retries,
			ExtrasAllow:    allow,
		}
		backend, err := passkeysbackend.NewDynamicProvider(cfg)
		if err != nil {
			klog.ErrorS(err, "Passkeys disabled: provider not configured")
		} else {
			provider.Passkeys = backend
		}

		linksBackend, err := passkeyregistrationlinksbackend.NewDynamicProvider(passkeyregistrationlinksbackend.Config{
			BaseConfig:     cfg.BaseConfig,
			ProviderURL:    cfg.ProviderURL,
			CAFile:         cfg.CAFile,
			ClientCertFile: cfg.ClientCertFile,
			ClientKeyFile:  cfg.ClientKeyFile,
			Timeout:        cfg.Timeout,
			ExtrasAllow:    cfg.ExtrasAllow,
		})
		if err != nil {
			klog.ErrorS(err, "Passkey registration links disabled: provider not configured")
		} else {
			provider.PasskeyRegistrationLinks = linksBackend
		}
	}

	return provider
}

// initEventsBackend creates a shared DynamicProvider for both core/v1 and events.k8s.io/v1 APIs
func (c *CompletedConfig) initEventsBackend() (*eventsbackend.DynamicProvider, error) {
	allow := make(map[string]struct{}, len(c.ExtraConfig.EventsProvider.ForwardExtras))
	for _, k := range c.ExtraConfig.EventsProvider.ForwardExtras {
		allow[k] = struct{}{}
	}

	cfg := eventsbackend.Config{
		BaseConfig:     c.ControlPlane.Generic.LoopbackClientConfig,
		ProviderURL:    c.ExtraConfig.EventsProvider.URL,
		CAFile:         c.ExtraConfig.EventsProvider.CAFile,
		ClientCertFile: c.ExtraConfig.EventsProvider.ClientCertFile,
		ClientKeyFile:  c.ExtraConfig.EventsProvider.ClientKeyFile,
		Timeout:        time.Duration(c.ExtraConfig.EventsProvider.TimeoutSeconds) * time.Second,
		Retries:        c.ExtraConfig.EventsProvider.Retries,
		ExtrasAllow:    allow,
	}

	backend, err := eventsbackend.NewDynamicProvider(cfg)
	if err != nil {
		klog.ErrorS(err, "Failed to initialize events proxy (EventsProxy feature gate is enabled)",
			"providerURL", cfg.ProviderURL,
			"caFile", cfg.CAFile,
			"clientCertFile", cfg.ClientCertFile,
			"clientKeyFile", cfg.ClientKeyFile)
		return nil, fmt.Errorf("failed to initialize events proxy: %w", err)
	}

	klog.InfoS("Events proxy initialized successfully (shared backend for core/v1 and events.k8s.io/v1)",
		"providerURL", cfg.ProviderURL)

	return backend, nil
}

func newEventsV1StorageProvider(backend *eventsbackend.DynamicProvider) controlplaneapiserver.RESTStorageProvider {
	return &eventsbackend.EventsV1StorageProvider{
		Backend: backend,
	}
}

// buildCoreProvider creates the core storage provider with optional events proxy support.
// If eventsBackend is provided (non-nil), events storage will be proxied through it.
func (c *CompletedConfig) buildCoreProvider(eventsBackend *eventsbackend.DynamicProvider) controlplaneapiserver.RESTStorageProvider {
	coreProvider := c.ControlPlane.NewCoreGenericConfig()

	if eventsBackend == nil {
		return coreProvider
	}

	return eventsbackend.WrapCoreProvider(coreProvider, eventsBackend)
}

func (c *Config) Complete() (CompletedConfig, error) {
	return CompletedConfig{&completedConfig{
		Options: c.Options,

		Aggregator:    c.Aggregator.Complete(),
		ControlPlane:  c.ControlPlane.Complete(),
		APIExtensions: c.APIExtensions.Complete(),

		DiscoveryRegistry: c.DiscoveryRegistry,

		AccessRules: c.AccessRules,

		ProjectStates: c.ProjectStates,

		Storage:      c.Storage,
		StorageGuard: c.StorageGuard,

		ExtraConfig: c.ExtraConfig,
	}}, nil
}

func NewConfig(opts options.CompletedOptions, guard *storagemode.Guard) (*Config, error) {
	registry := discoveryctx.NewRegistry()
	accessRules := access.NewRules()

	c := &Config{
		Options:           opts,
		DiscoveryRegistry: registry,
		AccessRules:       accessRules,
		StorageGuard:      guard,
	}

	miloScheme := runtime.NewScheme()
	discoveryapi.Install(miloScheme)
	discoveryapi.Install(legacyscheme.Scheme)
	identityapi.Install(miloScheme)
	identityapi.Install(legacyscheme.Scheme)
	quotaapi.Install(miloScheme)
	quotaapi.Install(legacyscheme.Scheme)

	apiResourceConfigSource := controlplane.DefaultAPIResourceConfigSource()
	apiResourceConfigSource.DisableResources(corev1.SchemeGroupVersion.WithResource("serviceaccounts"))
	apiResourceConfigSource.DisableResources(corev1.SchemeGroupVersion.WithResource("resourcequotas"))
	// Not served, and quota admission would wait forever on informers for it.
	apiResourceConfigSource.DisableVersions(resourcev1.SchemeGroupVersion)

	if utilfeature.DefaultFeatureGate.Enabled(features.EventsProxy) {
		apiResourceConfigSource.DisableResources(corev1.SchemeGroupVersion.WithResource("events"))
	}

	apiResourceConfigSource.EnableVersions(identityopenapi.SchemeGroupVersion)

	genericConfig, versionedInformers, storageFactory, err := controlplaneapiserver.BuildGenericConfig(
		opts,
		[]*runtime.Scheme{legacyscheme.Scheme, apiextensionsapiserver.Scheme, aggregatorscheme.Scheme, miloScheme},
		apiResourceConfigSource,
		openAPIDefinitions,
		nil,
	)
	if err != nil {
		return nil, err
	}

	loopbackClientConfig := genericConfig.LoopbackClientConfig
	if guard != nil {
		loopbackClientConfig.Wrap(storagemode.WithoutLeaseRetryAfter)
	}

	// Named requests for resources with access rules read the stored object
	// through the loopback client, which has full access and so isn't
	// narrowed by the rules itself.
	accessClient, err := dynamic.NewForConfig(rest.CopyConfig(loopbackClientConfig))
	if err != nil {
		return nil, fmt.Errorf("failed to create access rule client: %w", err)
	}
	buildHandlerChain := projectRouterChain(registry, accessRules, accessClient, loopbackClientConfig, c.StorageGuard)
	genericConfig.BuildHandlerChainFunc = buildHandlerChain

	serviceResolver := webhook.NewDefaultServiceResolver()

	// One watch of Projects for the whole process: admission plugins receive it
	// through this initializer.
	projectClient, err := dynamic.NewForConfig(rest.CopyConfig(genericConfig.LoopbackClientConfig))
	if err != nil {
		return nil, fmt.Errorf("failed to create project state client: %w", err)
	}
	projectStates := projectstate.NewCache(projectClient)
	c.ProjectStates = projectStates
	miloInits := miloInitializers(genericConfig.LoopbackClientConfig, projectStates, accessRules, c.StorageGuard)

	kubeAPIs, upstreamInits, err := controlplaneapiserver.CreateConfig(opts, genericConfig, versionedInformers, nil, storageFactory, serviceResolver, miloInits)
	if err != nil {
		return nil, err
	}
	c.ControlPlane = kubeAPIs
	c.ControlPlane.Generic.EffectiveVersion = apiservercompat.DefaultBuildEffectiveVersion()

	if kubeAPIs.Generic.LoopbackClientConfig != nil && kubeAPIs.Generic.TracerProvider != nil {
		kubeAPIs.Generic.LoopbackClientConfig.Wrap(tracing.WrapperFor(kubeAPIs.Generic.TracerProvider))
	}

	// The APIExtensions and aggregator servers get the same initializers as
	// the control plane, so a plugin is initialized the same way on each.
	combinedInits := append(slices.Clip(upstreamInits), miloInits...)

	authInfoResolver := webhook.NewDefaultAuthenticationInfoResolverWrapper(kubeAPIs.ProxyTransport, kubeAPIs.Generic.EgressSelector, kubeAPIs.Generic.LoopbackClientConfig, kubeAPIs.Generic.TracerProvider)
	apiExtensions, err := controlplaneapiserver.CreateAPIExtensionsConfig(*kubeAPIs.Generic, kubeAPIs.VersionedInformers, combinedInits, opts, 3, serviceResolver, authInfoResolver)
	if err != nil {
		return nil, err
	}
	apiExtensions.GenericConfig.BuildHandlerChainFunc = buildHandlerChain
	c.APIExtensions = apiExtensions

	// Add readiness check for quota validator to ensure cache is synced before serving traffic
	kubeAPIs.Generic.AddReadyzChecks(admissionquota.ReadinessCheck())

	// Start the shared view of Projects once the server serves, and hold traffic until it has synced
	kubeAPIs.Generic.AddPostStartHookOrDie("start-project-state-cache", projectStates.PostStartHook())
	kubeAPIs.Generic.AddReadyzChecks(projectStates.ReadinessCheck())

	// Hold traffic until every CRD's access rules are known. Requests that
	// arrive anyway are refused by the access filter rather than served
	// without rules. A CRD whose cached copy lags storage later doesn't fail
	// this check: the filter refuses just that CRD's resources, so a lag
	// shared by every replica can't take them all out of rotation.
	kubeAPIs.Generic.AddReadyzChecks(healthz.NamedCheck("milo-access-rules", func(*http.Request) error {
		return accessRules.Check()
	}))

	// Add post-start hook to bootstrap CRDs from embedded filesystem
	// This installs all CRDs EXCEPT infrastructure.miloapis.com group, which should remain in the infrastructure cluster
	kubeAPIs.Generic.AddPostStartHookOrDie("bootstrap-crds", func(ctx server.PostStartHookContext) error {
		// Read-only storage refuses the writes, and the CRDs are already
		// stored. The next start with writable storage installs them.
		if c.StorageGuard != nil && c.StorageGuard.ReadOnly() {
			klog.FromContext(ctx).Info("Skipping CRD bootstrap while storage is read-only")
			return nil
		}
		return bootstrapCRDsHook(ctx, kubeAPIs.Generic.LoopbackClientConfig)
	})

	c.APIExtensions.GenericConfig.DisabledPostStartHooks.Insert("start-legacy-token-tracking-controller")

	aggregator, err := controlplaneapiserver.CreateAggregatorConfig(*kubeAPIs.Generic, opts, kubeAPIs.VersionedInformers, serviceResolver, kubeAPIs.ProxyTransport, kubeAPIs.Extra.PeerProxy, combinedInits)
	if err != nil {
		return nil, err
	}
	aggregator.GenericConfig.BuildHandlerChainFunc = buildHandlerChain
	c.Aggregator = aggregator
	c.Aggregator.ExtraConfig.DisableRemoteAvailableConditionController = true
	c.Aggregator.GenericConfig.EffectiveVersion = apiservercompat.DefaultBuildEffectiveVersion()

	return c, nil
}

// projectRouterChain builds the handler chain each server in the chain uses: the stock chain with Milo's filters,
// wrapped by the project router, with the registry's filters innermost. Build it once: the servers share its filters.
func projectRouterChain(registry *discoveryctx.Registry, accessRules *access.Rules, accessClient dynamic.Interface, loopbackClientConfig *rest.Config, storageGuard *storagemode.Guard) func(http.Handler, *server.Config) http.Handler {
	registryFilters := discoveryctx.NewFilters(registry, utilfeature.DefaultFeatureGate.Enabled(features.DiscoveryContextFilter))
	certUIDs := certidentity.NewGuard(certidentity.NewLoopbackLookup(loopbackClientConfig), certidentity.DefaultTTL)
	return func(h http.Handler, c *server.Config) http.Handler {
		accessFilter := &access.Filter{Rules: accessRules, Authorizer: c.Authorization.Authorizer, Client: accessClient, Serializer: c.Serializer}
		return datumfilters.ProjectRouterWithRequestInfo(
			DefaultBuildHandlerChain(accessFilter.Wrap(registryFilters(h)), c, loopbackClientConfig, certUIDs, storageGuard), // build stock chain first
			c.RequestInfoResolver, // then wrap with router
		)
	}
}

// DefaultBuildHandlerChain builds the standard Kubernetes filter chain with Milo-specific filters
// openAPIDefinitions returns every definition the server's OpenAPI documents describe: Kubernetes' and the identity API's.
// The identity API's generated file also carries the apimachinery types it references; Kubernetes' own stay the source
// for those.
func openAPIDefinitions(ref openapicommon.ReferenceCallback) map[string]openapicommon.OpenAPIDefinition {
	definitions := generatedopenapi.GetOpenAPIDefinitions(ref)
	for name, definition := range identityopenapi.GetOpenAPIDefinitions(ref) {
		if _, ok := definitions[name]; !ok {
			definitions[name] = definition
		}
	}
	return definitions
}

func DefaultBuildHandlerChain(apiHandler http.Handler, c *server.Config, loopbackConfig *rest.Config, certUIDs *certidentity.Guard, storageGuard *storagemode.Guard) http.Handler {
	handler := apiHandler

	handler = datumfilters.UserUserInvitationListConstraintDecorator(handler, datumfilters.NewLoopbackUserEmailLookup(loopbackConfig))

	handler = filterlatency.TrackCompleted(handler)
	handler = genericapifilters.WithAuthorization(handler, c.Authorization.Authorizer, c.Serializer)
	handler = filterlatency.TrackStarted(handler, c.TracerProvider, "authorization")
	handler = datumfilters.WithUnservedParentSubresourceNotFound(handler, c.Serializer)

	if c.FlowControl != nil {
		workEstimatorCfg := flowcontrolrequest.DefaultWorkEstimatorConfig()
		requestWorkEstimator := flowcontrolrequest.NewWorkEstimator(
			c.StorageObjectCountTracker.Get, c.FlowControl.GetInterestedWatchCount, workEstimatorCfg, c.FlowControl.GetMaxSeats)
		handler = filterlatency.TrackCompleted(handler)
		handler = genericfilters.WithPriorityAndFairness(handler, c.LongRunningFunc, c.FlowControl, requestWorkEstimator, c.RequestTimeout/4)
		handler = filterlatency.TrackStarted(handler, c.TracerProvider, "priorityandfairness")
	} else {
		handler = genericfilters.WithMaxInFlightLimit(handler, c.MaxRequestsInFlight, c.MaxMutatingRequestsInFlight, c.LongRunningFunc)
	}

	handler = filterlatency.TrackCompleted(handler)
	handler = genericapifilters.WithAudit(handler, c.AuditBackend, c.AuditPolicyRuleEvaluator, c.LongRunningFunc)
	handler = filterlatency.TrackStarted(handler, c.TracerProvider, "audit")

	handler = datumfilters.AuditScopeAnnotationDecorator(handler)

	handler = datumfilters.UserContextAuthorizationDecorator(handler)
	handler = datumfilters.OrganizationContextAuthorizationDecorator(handler)
	handler = datumfilters.ProjectContextAuthorizationDecorator(handler)

	failedHandler := genericapifilters.Unauthorized(c.Serializer)
	failedHandler = genericapifilters.WithFailedAuthenticationAudit(failedHandler, c.AuditBackend, c.AuditPolicyRuleEvaluator)

	handler = filterlatency.TrackCompleted(handler)
	handler = impersonationfilters.WithImpersonation(handler, c.Authorization.Authorizer, c.Serializer)
	handler = filterlatency.TrackStarted(handler, c.TracerProvider, "impersonation")
	// Capture the authenticated identity before impersonation replaces it and
	// removes the request headers. This does not grant any additional access.
	handler = datumfilters.WithAuthenticationProvenance(handler)

	failedHandler = filterlatency.TrackCompleted(failedHandler)
	handler = filterlatency.TrackCompleted(handler)
	handler = genericapifilters.WithAuthentication(handler, certUIDs.Authenticator(c.Authentication.Authenticator), failedHandler, c.Authentication.APIAudiences, c.Authentication.RequestHeaderConfig)
	handler = filterlatency.TrackStarted(handler, c.TracerProvider, "authentication")

	handler = genericfilters.WithCORS(handler, c.CorsAllowedOriginList, nil, nil, nil, "true")

	// WithWarningRecorder must be wrapped by the timeout handler
	// to make the addition of warning headers threadsafe
	handler = genericapifilters.WithWarningRecorder(handler)

	// WithTimeoutForNonLongRunningRequests will call the rest of the request handling in a go-routine with the
	// context with deadline. The go-routine can keep running, while the timeout logic will return a timeout to the client.
	handler = genericfilters.WithTimeoutForNonLongRunningRequests(handler, c.LongRunningFunc)

	handler = genericapifilters.WithRequestDeadline(handler, c.AuditBackend, c.AuditPolicyRuleEvaluator,
		c.LongRunningFunc, c.Serializer, c.RequestTimeout)
	handler = genericfilters.WithWaitGroup(handler, c.LongRunningFunc, c.NonLongRunningRequestWaitGroup)
	if c.ShutdownWatchTerminationGracePeriod > 0 {
		handler = genericfilters.WithWatchTerminationDuringShutdown(handler, newWatchDrainSignal(c.ShutdownInitiatedNotify(), c.WatchRequestWaitGroup, watchDrainPollInterval), c.WatchRequestWaitGroup)
	}
	if c.SecureServing != nil && !c.SecureServing.DisableHTTP2 && c.GoawayChance > 0 {
		handler = genericfilters.WithProbabilisticGoaway(handler, c.GoawayChance)
	}
	handler = storagemode.WithGoawayWhileLeasesMoved(handler, storageGuard)
	handler = genericapifilters.WithCacheControl(handler)
	handler = genericfilters.WithHSTS(handler, c.HSTSDirectives)
	// if c.ShutdownSendRetryAfter {
	// 	handler = genericfilters.WithRetryAfter(handler, c.lifecycleSignals.NotAcceptingNewRequest.Signaled())
	// }
	handler = genericfilters.WithHTTPLogging(handler)
	handler = withCustomTracing(handler, c.TracerProvider)
	handler = genericapifilters.WithLatencyTrackers(handler)
	if c.FeatureGate.Enabled(genericfeatures.APIServingWithRoutine) {
		handler = routine.WithRoutine(handler, c.LongRunningFunc)
	}

	handler = datumfilters.OrganizationProjectListConstraintDecorator(handler)
	handler = datumfilters.UserOrganizationMembershipListConstraintDecorator(handler)
	handler = datumfilters.UserContactListConstraintDecorator(handler)
	handler = datumfilters.UserContactGroupMembershipListConstraintDecorator(handler)
	handler = datumfilters.UserContactGroupMembershipRemovalListConstraintDecorator(handler)
	handler = datumfilters.ContactGroupVisibilityWithoutPrivateDecorator(handler)
	handler = genericapifilters.WithRequestInfo(handler, c.RequestInfoResolver)
	handler = genericapifilters.WithRequestReceivedTimestamp(handler)
	// handler = genericapifilters.WithMuxAndDiscoveryComplete(handler, c.lifecycleSignals.MuxAndDiscoveryComplete.Signaled())
	handler = genericfilters.WithPanicRecovery(handler, c.RequestInfoResolver)
	handler = genericapifilters.WithAuditInit(handler)

	handler = datumfilters.OrganizationContextHandler(handler, c.Serializer)
	handler = datumfilters.UserContextHandler(handler, c.Serializer)

	return handler
}

// withCustomTracing provides tracing that always creates child spans for proper trace hierarchy
func withCustomTracing(handler http.Handler, tp trace.TracerProvider) http.Handler {
	opts := []otelhttp.Option{
		otelhttp.WithPropagators(tracing.Propagators()),
		otelhttp.WithTracerProvider(tp),
		otelhttp.WithServerName("milo-apiserver"),
		otelhttp.WithSpanNameFormatter(func(operation string, r *http.Request) string {
			ctx := r.Context()
			info, exist := request.RequestInfoFrom(ctx)
			if !exist || !info.IsResourceRequest {
				return r.Method
			}
			return getSpanNameFromRequestInfo(info, r)
		}),
	}

	wrappedHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL != nil {
			trace.SpanFromContext(r.Context()).SetAttributes(semconv.HTTPTarget(r.URL.RequestURI()))
		}
		handler.ServeHTTP(w, r)
	})

	return otelhttp.NewHandler(wrappedHandler, "MiloAPI", opts...)
}

// getSpanNameFromRequestInfo creates span names from Kubernetes request info
func getSpanNameFromRequestInfo(info *request.RequestInfo, r *http.Request) string {
	spanName := "/" + info.APIPrefix
	if info.APIGroup != "" {
		spanName += "/" + info.APIGroup
	}
	spanName += "/" + info.APIVersion
	if info.Namespace != "" {
		spanName += "/namespaces/{:namespace}"
	}
	spanName += "/" + info.Resource
	if info.Name != "" {
		spanName += "/" + "{:name}"
	}
	if info.Subresource != "" {
		spanName += "/" + info.Subresource
	}
	return r.Method + " " + spanName
}

// miloInitializers returns Milo's own admission plugin initializers: the
// loopback client, the legacy scheme for converting internal types (quota),
// the shared Project cache and the access rules. Every server in the chain
// gets this one list.
func miloInitializers(loopback *rest.Config, states *projectstate.Cache, rules *access.Rules, guard *storagemode.Guard) []admission.PluginInitializer {
	return []admission.PluginInitializer{
		initializer.LoopbackInitializer{Loopback: rest.CopyConfig(loopback)},
		initializer.ObjectConvertorInitializer{Convertor: legacyscheme.Scheme},
		initializer.ProjectStatesInitializer{States: states},
		initializer.AccessRulesInitializer{Rules: rules},
		initializer.StorageGuardInitializer{Guard: guard},
	}
}
