// Package storagemode makes the API server's storage read-only while a
// storage migration moves its objects.
package storagemode

import (
	"context"
	"sync/atomic"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/registry/generic"
	"k8s.io/apiserver/pkg/storage"
	"k8s.io/apiserver/pkg/storage/storagebackend"
	"k8s.io/apiserver/pkg/storage/storagebackend/factory"
	"k8s.io/client-go/tools/cache"
	k8smetrics "k8s.io/component-base/metrics"
	"k8s.io/component-base/metrics/legacyregistry"
	"k8s.io/klog/v2"

	infrav1alpha1 "go.miloapis.com/milo/pkg/apis/infrastructure/v1alpha1"
)

var readOnlyMetric = k8smetrics.NewGauge(&k8smetrics.GaugeOpts{
	Name:           "milo_storage_read_only",
	Help:           "1 while the API server's storage rejects every write, the server's own included, and 0 otherwise.",
	StabilityLevel: k8smetrics.ALPHA,
})

var writesInFlightMetric = k8smetrics.NewGauge(&k8smetrics.GaugeOpts{
	Name:           "milo_storage_writes_in_flight",
	Help:           "Writes to the API server's storage that are under way, the server's own included, other than to Leases.",
	StabilityLevel: k8smetrics.ALPHA,
})

var leaseWritesMetric = k8smetrics.NewGauge(&k8smetrics.GaugeOpts{
	Name:           "milo_storage_lease_writes",
	Help:           "1 while the API server's storage accepts writes to coordination.k8s.io Leases, and 0 otherwise.",
	StabilityLevel: k8smetrics.ALPHA,
})

var leaseWritesInFlightMetric = k8smetrics.NewGauge(&k8smetrics.GaugeOpts{
	Name:           "milo_storage_lease_writes_in_flight",
	Help:           "Writes to Leases in the API server's storage that are under way.",
	StabilityLevel: k8smetrics.ALPHA,
})

var infoMetric = k8smetrics.NewGaugeVec(&k8smetrics.GaugeOpts{
	Name: "milo_storage_info",
	Help: "1, labelled with the API server's version, the etcd prefix it keeps shared resources under, " +
		"and the storage engine it serves from. A storage migration checks the version and prefix are the same " +
		"on both sides of the move, and that each side serves the engine the move names for it.",
	StabilityLevel: k8smetrics.ALPHA,
}, []string{"version", "etcd_prefix", "storage"})

func init() {
	legacyregistry.MustRegister(readOnlyMetric, writesInFlightMetric, leaseWritesMetric, leaseWritesInFlightMetric, infoMetric)
}

// SetServerInfo exports the server's version, the etcd prefix it keeps shared
// resources under, and the storage engine it serves from.
func SetServerInfo(version, etcdPrefix, storage string) {
	infoMetric.WithLabelValues(version, etcdPrefix, storage).Set(1)
}

// A Guard rejects writes to the storage while it is read-only. The zero Guard
// accepts writes. Writes to Leases have a mode of their own, so leader
// election can keep working while every other write is held.
type Guard struct {
	readOnly, leasesReadOnly            atomic.Bool
	writesInFlight, leaseWritesInFlight atomic.Int64
}

// SetMode puts the storage in mode. Writes already past the guard finish.
func (g *Guard) SetMode(mode infrav1alpha1.StorageMode) {
	readOnly := mode != infrav1alpha1.StorageModeReadWrite
	leasesReadOnly := mode == infrav1alpha1.StorageModeReadOnly
	g.readOnly.Store(readOnly)
	g.leasesReadOnly.Store(leasesReadOnly)
	readOnlyMetric.Set(gauge(readOnly))
	leaseWritesMetric.Set(gauge(!leasesReadOnly))
}

func gauge(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// ReadOnly reports whether the storage rejects writes other than to Leases.
func (g *Guard) ReadOnly() bool { return g.readOnly.Load() }

// Mode returns the storage's mode.
func (g *Guard) Mode() infrav1alpha1.StorageMode {
	switch {
	case !g.ReadOnly():
		return infrav1alpha1.StorageModeReadWrite
	case g.LeaseWrites():
		return infrav1alpha1.StorageModeReadOnlyExceptLeases
	}
	return infrav1alpha1.StorageModeReadOnly
}

// LeaseWrites reports whether the storage accepts writes to Leases.
func (g *Guard) LeaseWrites() bool { return !g.leasesReadOnly.Load() }

// errReadOnly is a rejected write. The retry hint is in seconds.
var errReadOnly = apierrors.NewTooManyRequests("the API server is read-only while its storage moves; retry later", 5)

// errLeasesReadOnly is a rejected write to a Lease. Lease writes stop only
// while a move hands them to the other side's servers, which takes seconds,
// and leader election has to renew within its deadline.
var errLeasesReadOnly = apierrors.NewTooManyRequests("the API server's Leases are moving to other servers; retry", 1)

// WriteErr returns the error a write other than to a Lease gets while the
// storage is read-only, and nil otherwise.
func (g *Guard) WriteErr() error {
	if g.ReadOnly() {
		return errReadOnly
	}
	return nil
}

// WritesStopped reports whether no write other than to a Lease can reach the
// storage: it is read-only, and no write that saw it read-write is under way.
// A write counts itself before it reads the mode, so reading the mode first
// and the count second can't miss one.
func (g *Guard) WritesStopped() bool { return g.ReadOnly() && g.writesInFlight.Load() == 0 }

// LeaseWritesStopped reports whether no write to a Lease can reach the
// storage, as WritesStopped does for other writes.
func (g *Guard) LeaseWritesStopped() bool {
	return !g.LeaseWrites() && g.leaseWritesInFlight.Load() == 0
}

var (
	writesStoppedDesc = k8smetrics.NewDesc("milo_storage_writes_stopped",
		"1 once no write other than to a Lease can reach the API server's storage, the server's own included, and 0 otherwise.",
		nil, nil, k8smetrics.ALPHA, "")
	leaseWritesStoppedDesc = k8smetrics.NewDesc("milo_storage_lease_writes_stopped",
		"1 once no write to a Lease can reach the API server's storage, and 0 otherwise.",
		nil, nil, k8smetrics.ALPHA, "")
)

// Collector exports WritesStopped and LeaseWritesStopped, read from g at
// each scrape.
func (g *Guard) Collector() k8smetrics.StableCollector { return &stoppedCollector{guard: g} }

type stoppedCollector struct {
	k8smetrics.BaseStableCollector
	guard *Guard
}

func (c *stoppedCollector) DescribeWithStability(ch chan<- *k8smetrics.Desc) {
	ch <- writesStoppedDesc
	ch <- leaseWritesStoppedDesc
}

func (c *stoppedCollector) CollectWithStability(ch chan<- k8smetrics.Metric) {
	ch <- k8smetrics.NewLazyConstMetric(writesStoppedDesc, k8smetrics.GaugeValue, gauge(c.guard.WritesStopped()))
	ch <- k8smetrics.NewLazyConstMetric(leaseWritesStoppedDesc, k8smetrics.GaugeValue, gauge(c.guard.LeaseWritesStopped()))
}

// WritesInFlight returns how many writes other than to Leases are under way.
func (g *Guard) WritesInFlight() int64 { return g.writesInFlight.Load() }

// LeaseWritesInFlight returns how many writes to Leases are under way.
func (g *Guard) LeaseWritesInFlight() int64 { return g.leaseWritesInFlight.Load() }

// write returns errReadOnly, or errLeasesReadOnly for a Lease, while the storage rejects the write, a write to a
// Lease when lease is set, and otherwise runs f, counting the write as under
// way until f returns. It counts the write before it checks the mode, so a
// write that sees it accepted is counted by the time it no longer would be.
// verb and key name the write in the log.
func (g *Guard) write(lease bool, verb, key string, f func() error) error {
	inFlight, metric, rejected, rejection := &g.writesInFlight, writesInFlightMetric, g.ReadOnly, errReadOnly
	if lease {
		inFlight, metric, rejection = &g.leaseWritesInFlight, leaseWritesInFlightMetric, errLeasesReadOnly
		rejected = func() bool { return !g.LeaseWrites() }
	}
	inFlight.Add(1)
	metric.Inc()
	defer func() {
		inFlight.Add(-1)
		metric.Dec()
	}()
	if rejected() {
		klog.V(2).InfoS("Rejecting a write to read-only storage", "verb", verb, "key", key)
		return rejection
	}
	return f()
}

// leases is the resource whose writes the guard can accept while it rejects
// every other.
var leases = schema.GroupResource{Group: "coordination.k8s.io", Resource: "leases"}

// Decorate wraps decorate so that the storage it builds is behind the guard.
func (g *Guard) Decorate(decorate generic.StorageDecorator) generic.StorageDecorator {
	return func(cfg *storagebackend.ConfigForResource, resourcePrefix string, keyFunc func(runtime.Object) (string, error),
		newFunc, newListFunc func() runtime.Object, getAttrs storage.AttrFunc, triggerFn storage.IndexerFuncs, indexers *cache.Indexers,
	) (storage.Interface, factory.DestroyFunc, error) {
		s, destroy, err := decorate(cfg, resourcePrefix, keyFunc, newFunc, newListFunc, getAttrs, triggerFn, indexers)
		if err != nil {
			return nil, nil, err
		}
		return guardedStorage{Interface: s, guard: g, lease: cfg != nil && cfg.GroupResource == leases}, destroy, nil
	}
}

// guardedStorage is storage whose writes pass the guard first. lease is set
// for the storage of Leases.
type guardedStorage struct {
	storage.Interface
	guard *Guard
	lease bool
}

func (s guardedStorage) Create(ctx context.Context, key string, obj, out runtime.Object, ttl uint64) error {
	return s.guard.write(s.lease, "create", key, func() error { return s.Interface.Create(ctx, key, obj, out, ttl) })
}

func (s guardedStorage) Delete(ctx context.Context, key string, out runtime.Object, preconditions *storage.Preconditions,
	validateDeletion storage.ValidateObjectFunc, cachedExistingObject runtime.Object, opts storage.DeleteOptions) error {
	return s.guard.write(s.lease, "delete", key, func() error {
		return s.Interface.Delete(ctx, key, out, preconditions, validateDeletion, cachedExistingObject, opts)
	})
}

func (s guardedStorage) GuaranteedUpdate(ctx context.Context, key string, destination runtime.Object, ignoreNotFound bool,
	preconditions *storage.Preconditions, tryUpdate storage.UpdateFunc, cachedExistingObject runtime.Object) error {
	return s.guard.write(s.lease, "update", key, func() error {
		return s.Interface.GuaranteedUpdate(ctx, key, destination, ignoreNotFound, preconditions, tryUpdate, cachedExistingObject)
	})
}
