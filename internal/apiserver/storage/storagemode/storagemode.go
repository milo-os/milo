// Package storagemode makes the API server's storage read-only while a
// storage migration moves its objects.
package storagemode

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sync/atomic"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/registry/generic"
	"k8s.io/apiserver/pkg/server/healthz"
	"k8s.io/apiserver/pkg/storage"
	"k8s.io/apiserver/pkg/storage/storagebackend"
	"k8s.io/apiserver/pkg/storage/storagebackend/factory"
	"k8s.io/client-go/tools/cache"
	k8smetrics "k8s.io/component-base/metrics"
	"k8s.io/component-base/metrics/legacyregistry"
	"k8s.io/klog/v2"

	infrav1alpha1 "go.miloapis.com/milo/pkg/apis/infrastructure/v1alpha1"
)

// kind is a kind of write the guard holds: those to Leases, or all others.
// Lease writes follow the mode separately, so leader election keeps working
// while every other write is held.
type kind int

const (
	others kind = iota
	leases
)

// kinds holds what each kind of write exports, and the error a rejected one
// gets. The retry hints are in seconds: Lease writes stop only for the seconds
// a move takes to hand them to the other side's servers, and leader election
// has to renew within its deadline.
var kinds = [...]struct {
	inFlight          *k8smetrics.Gauge
	readOnly, stopped *k8smetrics.Desc
	rejection         error
}{
	others: {
		readOnly: k8smetrics.NewDesc("milo_storage_read_only",
			"1 while the API server's storage rejects writes other than to Leases, the server's own included, and 0 otherwise.",
			nil, nil, k8smetrics.ALPHA, ""),
		inFlight: k8smetrics.NewGauge(&k8smetrics.GaugeOpts{
			Name:           "milo_storage_writes_in_flight",
			Help:           "Writes to the API server's storage other than to Leases that are under way, the server's own included.",
			StabilityLevel: k8smetrics.ALPHA,
		}),
		stopped: k8smetrics.NewDesc("milo_storage_writes_stopped",
			"1 once no write other than to a Lease can reach the API server's storage, the server's own included, and 0 otherwise.",
			nil, nil, k8smetrics.ALPHA, ""),
		rejection: apierrors.NewTooManyRequests("the API server is read-only while its storage moves; retry later", 5),
	},
	leases: {
		readOnly: k8smetrics.NewDesc("milo_storage_leases_read_only",
			"1 while the API server's storage rejects writes to coordination.k8s.io Leases, and 0 otherwise.",
			nil, nil, k8smetrics.ALPHA, ""),
		inFlight: k8smetrics.NewGauge(&k8smetrics.GaugeOpts{
			Name:           "milo_storage_lease_writes_in_flight",
			Help:           "Writes to Leases in the API server's storage that are under way.",
			StabilityLevel: k8smetrics.ALPHA,
		}),
		stopped: k8smetrics.NewDesc("milo_storage_lease_writes_stopped",
			"1 once no write to a Lease can reach the API server's storage, and 0 otherwise.",
			nil, nil, k8smetrics.ALPHA, ""),
		rejection: apierrors.NewTooManyRequests("the API server's Leases are moving to other servers; retry", 1),
	},
}

var infoMetric = k8smetrics.NewGaugeVec(&k8smetrics.GaugeOpts{
	Name: "milo_storage_info",
	Help: "1, labelled with the API server's version, the etcd prefix it keeps shared resources under, " +
		"the storage engine it serves from, the storage migration it follows, how long it waits " +
		"before it stops listening and for its watches to close once it shuts down, and the hash of " +
		"its encryption config, none, or reloads when it reloads the config automatically. A storage migration checks these before it holds writes.",
	StabilityLevel: k8smetrics.ALPHA,
}, []string{"version", "etcd_prefix", "storage", "migration", "shutdown_delay", "watch_termination_grace", "encryption_config"})

var identityMetric = k8smetrics.NewGaugeVec(&k8smetrics.GaugeOpts{
	Name: "milo_storage_identity",
	Help: "1, labelled with the storage the API server reaches: an etcd cluster's ID, or a CockroachDB " +
		"database's. A storage migration checks it against the storage it moves.",
	StabilityLevel: k8smetrics.ALPHA,
}, []string{"id"})

var floorMetric = k8smetrics.NewGauge(&k8smetrics.GaugeOpts{
	Name: "milo_storage_revision_floor",
	Help: "Every project's revision before its first write, as a CockroachDB-backed API server read it " +
		"when it started, which a storage migration checks against the floor its copy set. 0 on etcd.",
	StabilityLevel: k8smetrics.ALPHA,
})

func init() {
	for _, k := range kinds {
		legacyregistry.MustRegister(k.inFlight)
	}
	legacyregistry.MustRegister(infoMetric, identityMetric, floorMetric)
}

// ServerInfo is what an API server reports about itself for storage moves.
type ServerInfo struct {
	Version, EtcdPrefix, Storage string
	// Migration is the StorageMigration the server follows, as
	// <namespace>/<name>, or empty when it follows none.
	Migration string
	// ShutdownDelay is how long a server that shuts down keeps listening,
	// and WatchTerminationGrace how long it then gives its watches to close.
	ShutdownDelay, WatchTerminationGrace time.Duration
	// EncryptionConfig is the hash EncryptionConfigHash gives the server's
	// encryption config, or "none".
	EncryptionConfig string
}

// EncryptionConfigReloads is the encryption config a server reports when it
// reloads its config automatically, since a hash taken when it starts may not
// be the config it uses later.
const EncryptionConfigReloads = "reloads"

// EncryptionConfigHash hashes the encryption config at path as the API server
// does when it loads it, returns "none" for an empty path, and
// EncryptionConfigReloads when the server reloads its config automatically.
// Otherwise a server loads its encryption config once, so the hash it takes
// when it starts is the config it uses.
//
// upstream's apiserver_encryption_config_controller_last_config_info carries
// the same hash, but a server without encryption doesn't export it, so a
// rename of that alpha metric would read as every server having none.
func EncryptionConfigHash(path string, reloads bool) (string, error) {
	switch {
	case path == "":
		return "none", nil
	case reloads:
		return EncryptionConfigReloads, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read the encryption config: %w", err)
	}
	return fmt.Sprintf("sha256:%x", sha256.Sum256(data)), nil
}

// SetServerInfo exports info.
func SetServerInfo(info ServerInfo) {
	infoMetric.WithLabelValues(info.Version, info.EtcdPrefix, info.Storage, info.Migration,
		info.ShutdownDelay.String(), info.WatchTerminationGrace.String(), info.EncryptionConfig).Set(1)
}

// SetStorageIdentity exports the storage the server reaches, and the
// revision floor it read from CockroachDB, or 0. Call it before Follow.
func (g *Guard) SetStorageIdentity(id string, floor int64) {
	g.identity = id
	identityMetric.WithLabelValues(id).Set(1)
	floorMetric.Set(float64(floor))
}

// StorageCheck fails while the server reaches another storage than the one
// the move it follows records as its destination.
func (g *Guard) StorageCheck() healthz.HealthChecker {
	return healthz.NamedCheck("storage-migration", func(*http.Request) error {
		if wrong := g.wrongStorage.Load(); wrong != nil {
			return errors.New(*wrong)
		}
		return nil
	})
}

// A Guard rejects writes to the storage that its mode doesn't allow. The zero
// Guard accepts writes.
type Guard struct {
	readOnly [len(kinds)]atomic.Bool
	inFlight [len(kinds)]atomic.Int64
	// underWay, when set, reports the writes the storage may still land after
	// their callers returned.
	underWay func(leases bool) int64
	// identity is the storage the server reaches, and wrongStorage why it
	// isn't the one the move records, if it isn't.
	identity     string
	wrongStorage atomic.Pointer[string]
	// modeChange is the change of the StorageMigration's modes the guard's
	// mode comes from.
	modeChange atomic.Int64
}

// CountWritesUnderWay makes writes the storage reports as under way count
// too, such as one whose caller gave up while its transaction runs. Call it
// before the guard takes writes.
func (g *Guard) CountWritesUnderWay(underWay func(leases bool) int64) { g.underWay = underWay }

// SetMode puts the storage in mode. Writes already past the guard finish.
func (g *Guard) SetMode(mode infrav1alpha1.StorageMode) {
	g.setReadOnly(others, mode != infrav1alpha1.StorageModeReadWrite)
	g.setReadOnly(leases, mode == infrav1alpha1.StorageModeReadOnly)
}

func (g *Guard) setReadOnly(k kind, readOnly bool) {
	g.readOnly[k].Store(readOnly)
}

// applyModeChange records that the guard's mode is the one the
// StorageMigration's status gave at its change n.
func (g *Guard) applyModeChange(n int64) { g.modeChange.Store(n) }

// Mode returns the storage's mode.
func (g *Guard) Mode() infrav1alpha1.StorageMode {
	switch {
	case !g.ReadOnly():
		return infrav1alpha1.StorageModeReadWrite
	case !g.LeasesReadOnly():
		return infrav1alpha1.StorageModeReadOnlyExceptLeases
	}
	return infrav1alpha1.StorageModeReadOnly
}

// ReadOnly reports whether the storage rejects writes other than to Leases.
func (g *Guard) ReadOnly() bool { return g.readOnly[others].Load() }

// LeasesReadOnly reports whether the storage rejects writes to Leases.
func (g *Guard) LeasesReadOnly() bool { return g.readOnly[leases].Load() }

// WriteErr returns the error a write other than to a Lease gets while the
// storage rejects it, and nil otherwise.
func (g *Guard) WriteErr() error {
	if g.ReadOnly() {
		return kinds[others].rejection
	}
	return nil
}

// stopped reports whether no write of kind k can reach the storage: it rejects
// them, and none that it accepted is under way. A write counts itself before
// it reads the mode, and the storage counts it before the guard stops, so
// reading the mode, then the guard's count, then the storage's can't miss
// one.
func (g *Guard) stopped(k kind) bool {
	return g.readOnly[k].Load() && g.inFlight[k].Load() == 0 && (g.underWay == nil || g.underWay(k == leases) == 0)
}

// write runs f unless the storage rejects writes of kind k, counting the write
// as under way until f returns. verb and key name the write in the log.
func (g *Guard) write(k kind, verb, key string, f func() error) error {
	g.inFlight[k].Add(1)
	kinds[k].inFlight.Inc()
	defer func() {
		g.inFlight[k].Add(-1)
		kinds[k].inFlight.Dec()
	}()
	if g.readOnly[k].Load() {
		klog.V(2).InfoS("Rejecting a write to read-only storage", "verb", verb, "key", key)
		return kinds[k].rejection
	}
	return f()
}

// modeChangeDesc describes the change of the StorageMigration's modes a
// server's mode comes from.
var modeChangeDesc = k8smetrics.NewDesc("milo_storage_mode_change",
	"The StorageMigration's count of mode changes when the API server took the mode it is in, so a storage migration tells a server's answer to its last change from one to an earlier change.",
	nil, nil, k8smetrics.ALPHA, "")

// Collector exports, at each scrape, the mode change the guard follows, then
// whether each kind of write is rejected and has stopped. It reads the change
// first, and the guard records it after the mode, so the scrape's mode is that
// change's or a later one's.
func (g *Guard) Collector() k8smetrics.StableCollector { return &stoppedCollector{guard: g} }

type stoppedCollector struct {
	k8smetrics.BaseStableCollector
	guard *Guard
}

func (c *stoppedCollector) DescribeWithStability(ch chan<- *k8smetrics.Desc) {
	ch <- modeChangeDesc
	for _, k := range kinds {
		ch <- k.readOnly
		ch <- k.stopped
	}
}

func (c *stoppedCollector) CollectWithStability(ch chan<- k8smetrics.Metric) {
	ch <- k8smetrics.NewLazyConstMetric(modeChangeDesc, k8smetrics.GaugeValue, float64(c.guard.modeChange.Load()))
	for k := range kinds {
		ch <- k8smetrics.NewLazyConstMetric(kinds[k].readOnly, k8smetrics.GaugeValue, gauge(c.guard.readOnly[k].Load()))
		ch <- k8smetrics.NewLazyConstMetric(kinds[k].stopped, k8smetrics.GaugeValue, gauge(c.guard.stopped(kind(k))))
	}
}

func gauge(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// leaseResource is the resource whose writes are of kind leases.
var leaseResource = schema.GroupResource{Group: "coordination.k8s.io", Resource: "leases"}

// Decorate wraps decorate so that the storage it builds is behind the guard.
func (g *Guard) Decorate(decorate generic.StorageDecorator) generic.StorageDecorator {
	return func(cfg *storagebackend.ConfigForResource, resourcePrefix string, keyFunc func(runtime.Object) (string, error),
		newFunc, newListFunc func() runtime.Object, getAttrs storage.AttrFunc, triggerFn storage.IndexerFuncs, indexers *cache.Indexers,
	) (storage.Interface, factory.DestroyFunc, error) {
		s, destroy, err := decorate(cfg, resourcePrefix, keyFunc, newFunc, newListFunc, getAttrs, triggerFn, indexers)
		if err != nil {
			return nil, nil, err
		}
		k := others
		if cfg != nil && cfg.GroupResource == leaseResource {
			k = leases
		}
		return guardedStorage{Interface: s, guard: g, kind: k}, destroy, nil
	}
}

// guardedStorage is storage whose writes, all of one kind, pass the guard
// first.
type guardedStorage struct {
	storage.Interface
	guard *Guard
	kind  kind
}

func (s guardedStorage) Create(ctx context.Context, key string, obj, out runtime.Object, ttl uint64) error {
	return s.guard.write(s.kind, "create", key, func() error { return s.Interface.Create(ctx, key, obj, out, ttl) })
}

func (s guardedStorage) Delete(ctx context.Context, key string, out runtime.Object, preconditions *storage.Preconditions,
	validateDeletion storage.ValidateObjectFunc, cachedExistingObject runtime.Object, opts storage.DeleteOptions) error {
	return s.guard.write(s.kind, "delete", key, func() error {
		return s.Interface.Delete(ctx, key, out, preconditions, validateDeletion, cachedExistingObject, opts)
	})
}

func (s guardedStorage) GuaranteedUpdate(ctx context.Context, key string, destination runtime.Object, ignoreNotFound bool,
	preconditions *storage.Preconditions, tryUpdate storage.UpdateFunc, cachedExistingObject runtime.Object) error {
	return s.guard.write(s.kind, "update", key, func() error {
		return s.Interface.GuaranteedUpdate(ctx, key, destination, ignoreNotFound, preconditions, tryUpdate, cachedExistingObject)
	})
}
