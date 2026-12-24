package app

import (
	"context"
	"fmt"
	"net/http"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/spf13/pflag"
	"go.etcd.io/etcd/client/pkg/v3/transport"
	clientv3 "go.etcd.io/etcd/client/v3"
	"k8s.io/apiserver/pkg/registry/generic"
	"k8s.io/apiserver/pkg/server/healthz"
	"k8s.io/apiserver/pkg/storage/storagebackend"
	"k8s.io/client-go/tools/cache"
	"k8s.io/component-base/metrics/legacyregistry"
	"k8s.io/klog/v2"

	"go.miloapis.com/milo/internal/apiserver/storage/etcdshared"
	projectstorage "go.miloapis.com/milo/internal/apiserver/storage/project"
	"go.miloapis.com/milo/internal/apiserver/storage/storagemode"
	infracluster "go.miloapis.com/milo/internal/infra-cluster"
	infrav1alpha1 "go.miloapis.com/milo/pkg/apis/infrastructure/v1alpha1"
	"go.miloapis.com/milo/pkg/storage/cockroach"
	"go.miloapis.com/milo/pkg/storage/migration"
)

const (
	storageEngineEtcd        = "etcd"
	storageEngineCockroachDB = "cockroachdb"

	watchFeedChangefeed = "changefeed"
	watchFeedKafka      = "kafka"
)

type storageOptions struct {
	engine        string
	migration     string
	infraCluster  infracluster.Options
	dsn           cockroach.DSN
	maxConns      int32
	groupCommit   bool
	projectWrites int
	transactions  int
	lists         int
	objectCache   cockroach.ObjectCacheLimits
	// objectCacheSize is --cockroachdb-object-cache-size, and
	// objectCacheSizeFlag says whether the operator gave it.
	objectCacheSize     resource.QuantityValue
	objectCacheSizeFlag *pflag.Flag
	admissionWait       time.Duration
	replayWindow        time.Duration
	replayEvents        int
	lagReadiness        time.Duration
	migrate             bool
	sink                cockroach.Sink
	sinkConfig          string
	watchFeed           string
	kafka               kafkaOptions
}

func newStorageOptions() storageOptions {
	return storageOptions{
		engine:          storageEngineEtcd,
		infraCluster:    infracluster.Options{KubeconfigFile: "-"},
		maxConns:        64,
		groupCommit:     true,
		admissionWait:   time.Second,
		replayWindow:    5 * time.Minute,
		replayEvents:    1024,
		watchFeed:       watchFeedChangefeed,
		kafka:           kafkaOptions{topic: "objects"},
		objectCache:     cockroach.ObjectCacheLimits{Entries: 100_000, IdleTimeout: 10 * time.Minute},
		objectCacheSize: resource.QuantityValue{Quantity: *resource.NewQuantity(defaultObjectCacheSize, resource.BinarySI)},
	}
}

func (o *storageOptions) addFlags(fs *pflag.FlagSet) {
	fs.StringVar(&o.engine, "storage-engine", o.engine, "Where the API server stores resources: etcd, or cockroachdb (experimental). Before switching to cockroachdb, apply its schema with \"milo storage migrate\" or --cockroachdb-migrate-on-start.")
	fs.StringVar(&o.migration, "storage-migration", o.migration, "A StorageMigration in the infrastructure cluster, as <namespace>/<name>, whose status gives this server's storage its mode: ReadWrite; ReadOnlyExceptLeases, where reads, watches and writes to Leases work and every other write, the server's own included, fails with 429 Too Many Requests; or ReadOnly, where every write fails. The server doesn't serve until it has read a mode. Set it only for a move between storages.")
	o.infraCluster.AddFlags(fs)
	fs.Var(&o.dsn, "cockroachdb-dsn", "Connection string for the CockroachDB database, such as postgresql://milo@cockroachdb:26257/milo?sslmode=verify-full. Required with --storage-engine=cockroachdb.")
	fs.BoolVar(&o.migrate, "cockroachdb-migrate-on-start", o.migrate, "Apply pending schema migrations when the server starts, as \"milo storage migrate\" does. Servers starting together take turns. The database user then needs permission to change the schema and cluster settings.")
	fs.Var(&o.sink, "cockroachdb-changefeed-sink", "With --cockroachdb-migrate-on-start, keep one changefeed job writing every change to this kafka:// sink, for servers with --cockroachdb-watch-feed=kafka. \"none\" cancels the job. The database user also needs the EXTERNALIOIMPLICITACCESS privilege. Experimental.")
	fs.StringVar(&o.sinkConfig, "cockroachdb-changefeed-sink-config", o.sinkConfig, "With --cockroachdb-changefeed-sink: Producer settings for the changefeed job, as the JSON object CockroachDB takes as kafka_sink_config, such as {\"Flush\": {\"Frequency\": \"2ms\", \"Messages\": 500}}. RequiredAcks defaults to ALL. Changing it replaces the job, which carries on from where the old one got to. Experimental.")
	fs.StringVar(&o.watchFeed, "cockroachdb-watch-feed", o.watchFeed, "Where watches get changes from: changefeed, a changefeed this server runs, or kafka, the topic the shared changefeed job writes (experimental).")
	o.kafka.addFlags(fs)
	fs.Int32Var(&o.maxConns, "cockroachdb-max-conns", o.maxConns, "Maximum number of connections the server opens to CockroachDB.")

	fs.BoolVar(&o.groupCommit, "cockroachdb-group-commit", o.groupCommit, "Commit concurrent writes to the same project in one transaction, which raises how fast a busy project can write. A write with nothing to batch commits right away. Turn this off to rule batching out while debugging.")
	fs.IntVar(&o.projectWrites, "cockroachdb-max-project-writes-in-flight", o.projectWrites, "Maximum number of writes to one project in progress at a time. Further writes wait up to --cockroachdb-write-admission-wait, then fail with 429 Too Many Requests. If unset, the limit is 256.")
	fs.Var(&o.objectCacheSize, "cockroachdb-object-cache-size", "Maximum memory for decoded custom resources kept between reads. A repeated read of an unchanged object copies it instead of decoding it again. Defaults to 5% of GOMEMLIMIT or 256Mi, whichever is smaller. 0, or a default under 1Mi, disables the cache.")
	o.objectCacheSizeFlag = fs.Lookup("cockroachdb-object-cache-size")
	fs.IntVar(&o.objectCache.Entries, "cockroachdb-object-cache-entries", o.objectCache.Entries, "Maximum number of objects in the object cache.")
	fs.DurationVar(&o.objectCache.IdleTimeout, "cockroachdb-object-cache-idle-timeout", o.objectCache.IdleTimeout, "Duration after which an object no read has used is evicted from the object cache.")
	fs.IntVar(&o.lists, "cockroachdb-max-lists-in-flight", o.lists, "Maximum number of lists reading from CockroachDB at a time on this server, each holding a connection while it decodes its rows. Further lists wait for their turn for as long as their request lasts, while gets and writes still find a connection. Defaults to half of --cockroachdb-max-conns, 32 with the default pool of 64.")
	fs.IntVar(&o.transactions, "cockroachdb-max-transactions-in-flight", o.transactions, "Maximum number of write transactions in progress at a time on this server. With group commit, one transaction can carry many writes. Further transactions wait up to --cockroachdb-write-admission-wait, then fail with 429 Too Many Requests. Defaults to three quarters of --cockroachdb-max-conns, 48 with the default pool of 64.")
	fs.DurationVar(&o.admissionWait, "cockroachdb-write-admission-wait", o.admissionWait, "How long a write waits for a free slot under either in-flight limit before it fails with 429 Too Many Requests.")

	fs.DurationVar(&o.replayWindow, "cockroachdb-watch-replay-window", o.replayWindow, "How far back a watch can resume. A client asking for an older resource version gets 410 Gone and lists again, and reads at a past resource version reach back the same distance. Must stay under half the objects table's garbage-collection TTL (1 hour), so under 30 minutes. The server checks this when it starts.")
	fs.IntVar(&o.replayEvents, "cockroachdb-watch-replay-events", o.replayEvents, "Maximum number of recent events kept per project for resuming watches, within the replay window.")
	fs.DurationVar(&o.lagReadiness, "cockroachdb-watch-lag-readiness", o.lagReadiness, "Report the server not ready while watches lag further behind writes than this. Lag usually comes from the database, so this can take out every apiserver at once. If unset, readiness ignores lag, which still shows in the metrics.")
}

func (o storageOptions) validate() error {
	if o.migration != "" {
		if namespace, name, err := cache.SplitMetaNamespaceKey(o.migration); err != nil || namespace == "" || name == "" {
			return fmt.Errorf("--storage-migration must be <namespace>/<name>, got %q", o.migration)
		}
	}
	switch o.engine {
	case storageEngineEtcd:
		return nil
	case storageEngineCockroachDB:
		if o.dsn == "" {
			return fmt.Errorf("--cockroachdb-dsn is required with --storage-engine=%s", storageEngineCockroachDB)
		}
		if o.maxConns < 1 {
			return fmt.Errorf("--cockroachdb-max-conns must be at least 1, got %d", o.maxConns)
		}
		if o.projectWrites < 0 || o.transactions < 0 || o.lists < 0 {
			return fmt.Errorf("CockroachDB write and list limits cannot be negative")
		}
		if err := o.validateObjectCache(); err != nil {
			return err
		}
		if o.watchFeed != watchFeedChangefeed && o.watchFeed != watchFeedKafka {
			return fmt.Errorf("--cockroachdb-watch-feed must be %s or %s, got %q", watchFeedChangefeed, watchFeedKafka, o.watchFeed)
		}
		if o.watchFeed == watchFeedKafka && len(o.kafka.brokers) == 0 {
			return fmt.Errorf("--cockroachdb-kafka-brokers is required with --cockroachdb-watch-feed=%s", watchFeedKafka)
		}
		if o.sink != "" && !o.migrate {
			return fmt.Errorf("--cockroachdb-changefeed-sink needs --cockroachdb-migrate-on-start")
		}
		if o.sinkConfig != "" && o.sink == "" {
			return fmt.Errorf("--cockroachdb-changefeed-sink-config needs --cockroachdb-changefeed-sink")
		}
		if o.admissionWait <= 0 || o.replayWindow <= 0 || o.replayEvents < 1 || o.lagReadiness < 0 {
			return fmt.Errorf("--cockroachdb-write-admission-wait, --cockroachdb-watch-replay-window and --cockroachdb-watch-replay-events must be positive, and --cockroachdb-watch-lag-readiness cannot be negative")
		}
		return nil
	default:
		return fmt.Errorf("--storage-engine must be %s or %s, got %q", storageEngineEtcd, storageEngineCockroachDB, o.engine)
	}
}

// storageMigrationFollowTimeout bounds how long a server waits for its mode
// before it exits.
const storageMigrationFollowTimeout = 2 * time.Minute

// storageGuard returns the guard that holds this server's storage to the mode
// of --storage-migration, or nil when it isn't set.
func (o storageOptions) storageGuard() *storagemode.Guard {
	if o.migration == "" {
		return nil
	}
	guard := &storagemode.Guard{}
	legacyregistry.CustomMustRegister(guard.Collector())
	return guard
}

// followStorageMigration keeps guard in the mode --storage-migration gives
// this server's storage, when it is set.
func (o storageOptions) followStorageMigration(ctx context.Context, guard *storagemode.Guard) error {
	if o.migration == "" {
		return nil
	}
	namespace, name, _ := cache.SplitMetaNamespaceKey(o.migration)
	config, err := o.infraCluster.GetClient()
	if err != nil {
		return fmt.Errorf("infrastructure cluster config for --storage-migration: %w", err)
	}
	lw, err := storagemode.NewStorageMigrationListWatch(config, namespace, name)
	if err != nil {
		return err
	}
	t := infrav1alpha1.StorageTypeEtcd
	if o.engine == storageEngineCockroachDB {
		t = infrav1alpha1.StorageTypeCockroachDB
	}
	if err := storagemode.Follow(ctx, lw, namespace, name, t, guard, storageMigrationFollowTimeout); err != nil {
		return err
	}
	klog.InfoS("Following the storage mode of a StorageMigration", "storageMigration", o.migration, "storage", t, "mode", guard.Mode())
	if t == infrav1alpha1.StorageTypeEtcd {
		go requestProgressWhileReadOnly(ctx, guard, readOnlyProgressInterval, etcdshared.RequestProgress)
	}
	return nil
}

// readOnlyProgressInterval is how often a read-only etcd-backed server asks
// etcd for its watches' progress, one request per watch cache. A move records
// the freeze revision some time after making servers read-only, and watch
// caches bookmark their watchers about once a minute, so watches drained a
// minute or more after the freeze carry a revision past it.
const readOnlyProgressInterval = 10 * time.Second

// requestProgressWhileReadOnly calls request every interval while guard is
// read-only, until ctx ends. A quiet resource's watch cache otherwise keeps a
// revision from before the freeze, and its watchers resume on the destination
// from below it and relist.
func requestProgressWhileReadOnly(ctx context.Context, guard *storagemode.Guard, interval time.Duration, request func(context.Context) error) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if !guard.ReadOnly() {
			continue
		}
		if err := request(ctx); err != nil && ctx.Err() == nil {
			klog.ErrorS(err, "Asking etcd for the progress of the watches")
		}
	}
}

func (o storageOptions) withoutEtcdServersError(errs []error) []error {
	if o.engine != storageEngineCockroachDB {
		return errs
	}
	return slices.DeleteFunc(errs, func(err error) bool {
		return strings.Contains(err.Error(), "--etcd-servers must be specified")
	})
}

func (o storageOptions) open(ctx context.Context, guard *storagemode.Guard) (generic.StorageDecorator, func(), healthz.HealthChecker, error) {
	if o.engine != storageEngineCockroachDB {
		return nil, func() {}, nil, nil
	}
	opts := []cockroach.Option{
		cockroach.MaxConns(o.maxConns),
		cockroach.MaxProjectWritesInFlight(o.projectWrites),
		cockroach.MaxTransactionsInFlight(o.transactions),
		cockroach.MaxListsInFlight(o.lists),
		cockroach.ObjectCache(o.objectCacheLimits()),
		cockroach.AdmissionWait(o.admissionWait),
		cockroach.WatchReplay(o.replayWindow, o.replayEvents),
		cockroach.WatchLagReadiness(o.lagReadiness),
		cockroach.GroupCommit(o.groupCommit),
	}
	if o.migrate {
		opts = append(opts, cockroach.MigrateOnOpen(cockroach.ChangefeedSink(o.sink), cockroach.ChangefeedSinkConfig(o.sinkConfig)))
	}
	if o.watchFeed == watchFeedKafka {
		kafka, err := o.kafka.config()
		if err != nil {
			return nil, nil, nil, err
		}
		opts = append(opts, cockroach.KafkaFeed(kafka))
	}
	backend, err := cockroach.Open(ctx, string(o.dsn), opts...)
	if err != nil {
		return nil, nil, nil, err
	}
	if guard != nil {
		id, err := backend.Identity(ctx)
		if err != nil {
			backend.Close()
			return nil, nil, nil, err
		}
		guard.SetStorageIdentity(id, backend.RevisionFloor())
	}
	if guard != nil {
		guard.CountWritesUnderWay(backend.WritesUnderWay)
	}
	klog.InfoS("Storing resources in CockroachDB", "maxConns", o.maxConns, "groupCommit", o.groupCommit, "migrateOnStart", o.migrate,
		"replayWindow", o.replayWindow, "replayEvents", o.replayEvents, "lagReadiness", o.lagReadiness, "watchFeed", o.watchFeed)
	check := healthz.NamedCheck("cockroachdb", func(r *http.Request) error {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := backend.Ping(ctx); err != nil {
			return err
		}
		return backend.WatchReady()
	})
	return cockroach.Decorator(backend, projectstorage.ProjectFromPrefix), backend.Close, check, nil
}

// reportEtcdIdentity exports the etcd cluster the server keeps its objects in,
// which a storage migration checks against the one it moves.
func reportEtcdIdentity(ctx context.Context, guard *storagemode.Guard, t storagebackend.TransportConfig, prefix string) error {
	layout, err := migration.NewEtcdLayout(prefix)
	if err != nil {
		return err
	}
	cfg := clientv3.Config{Endpoints: t.ServerList, DialTimeout: 10 * time.Second, Context: ctx}
	if t.CertFile != "" || t.TrustedCAFile != "" {
		tlsInfo := transport.TLSInfo{CertFile: t.CertFile, KeyFile: t.KeyFile, TrustedCAFile: t.TrustedCAFile}
		tls, err := tlsInfo.ClientConfig()
		if err != nil {
			return fmt.Errorf("load the etcd TLS files: %w", err)
		}
		cfg.TLS = tls
	}
	c, err := clientv3.New(cfg)
	if err != nil {
		return fmt.Errorf("connect to etcd: %w", err)
	}
	defer c.Close()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	id, err := migration.EtcdIdentity(ctx, c, layout)
	if err != nil {
		return err
	}
	guard.SetStorageIdentity(id, 0)
	return nil
}

func (o storageOptions) validateObjectCache() error {
	l, size := o.objectCache, o.objectCacheSize.Quantity
	switch {
	case size.Sign() < 0 || size.MilliValue()%1000 != 0:
		return fmt.Errorf("--cockroachdb-object-cache-size must be a whole number of bytes, such as 512Mi, got %s", size.String())
	case !size.IsZero() && size.Value() < cockroach.MinObjectCacheSize:
		return fmt.Errorf("--cockroachdb-object-cache-size must be 0 or at least 1Mi, got %s", size.String())
	case l.Entries < cockroach.MinObjectCacheEntries:
		return fmt.Errorf("--cockroachdb-object-cache-entries must be at least %d, got %d", cockroach.MinObjectCacheEntries, l.Entries)
	case l.IdleTimeout < cockroach.MinObjectCacheIdleTimeout:
		return fmt.Errorf("--cockroachdb-object-cache-idle-timeout must be at least %s, got %s", cockroach.MinObjectCacheIdleTimeout, l.IdleTimeout)
	}
	return nil
}

// defaultObjectCacheSize is --cockroachdb-object-cache-size's default, before
// the cap at a share of the memory limit.
const defaultObjectCacheSize = 256 << 20

// objectCacheLimits returns the object cache's limits. Unless the operator set
// the size, it is the default or 5% of GOMEMLIMIT, whichever is less, so a
// burst of reads can't take much of a small server's memory.
func (o storageOptions) objectCacheLimits() cockroach.ObjectCacheLimits {
	l := o.objectCache
	l.Size = o.objectCacheSize.Value()
	if o.objectCacheSizeFlag == nil || !o.objectCacheSizeFlag.Changed {
		l.Size = cappedObjectCacheSize(l.Size, debug.SetMemoryLimit(-1))
		klog.InfoS("Sized the CockroachDB object cache", "size", resource.NewQuantity(l.Size, resource.BinarySI))
	}
	return l
}

// cappedObjectCacheSize caps size at 5% of memLimit, which is math.MaxInt64
// when no limit is set. A cap under 1Mi turns the cache off.
func cappedObjectCacheSize(size, memLimit int64) int64 {
	size = min(size, memLimit/20)
	if size < cockroach.MinObjectCacheSize {
		return 0
	}
	return size
}
