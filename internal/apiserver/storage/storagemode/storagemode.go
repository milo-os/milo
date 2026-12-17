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
	readOnly, inFlight *k8smetrics.Gauge
	stopped            *k8smetrics.Desc
	rejection          error
}{
	others: {
		readOnly: k8smetrics.NewGauge(&k8smetrics.GaugeOpts{
			Name:           "milo_storage_read_only",
			Help:           "1 while the API server's storage rejects writes other than to Leases, the server's own included, and 0 otherwise.",
			StabilityLevel: k8smetrics.ALPHA,
		}),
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
		readOnly: k8smetrics.NewGauge(&k8smetrics.GaugeOpts{
			Name:           "milo_storage_leases_read_only",
			Help:           "1 while the API server's storage rejects writes to coordination.k8s.io Leases, and 0 otherwise.",
			StabilityLevel: k8smetrics.ALPHA,
		}),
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
		"and the storage engine it serves from. A storage migration checks the version and prefix are the same " +
		"on both sides of the move, and that each side serves the engine the move names for it.",
	StabilityLevel: k8smetrics.ALPHA,
}, []string{"version", "etcd_prefix", "storage"})

func init() {
	for _, k := range kinds {
		legacyregistry.MustRegister(k.readOnly, k.inFlight)
	}
	legacyregistry.MustRegister(infoMetric)
}

// SetServerInfo exports the server's version, the etcd prefix it keeps shared
// resources under, and the storage engine it serves from.
func SetServerInfo(version, etcdPrefix, storage string) {
	infoMetric.WithLabelValues(version, etcdPrefix, storage).Set(1)
}

// A Guard rejects writes to the storage that its mode doesn't allow. The zero
// Guard accepts writes.
type Guard struct {
	readOnly [len(kinds)]atomic.Bool
	inFlight [len(kinds)]atomic.Int64
}

// SetMode puts the storage in mode. Writes already past the guard finish.
func (g *Guard) SetMode(mode infrav1alpha1.StorageMode) {
	g.setReadOnly(others, mode != infrav1alpha1.StorageModeReadWrite)
	g.setReadOnly(leases, mode == infrav1alpha1.StorageModeReadOnly)
}

func (g *Guard) setReadOnly(k kind, readOnly bool) {
	g.readOnly[k].Store(readOnly)
	kinds[k].readOnly.Set(gauge(readOnly))
}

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
// it reads the mode, so reading the mode first and the count second can't
// miss one.
func (g *Guard) stopped(k kind) bool { return g.readOnly[k].Load() && g.inFlight[k].Load() == 0 }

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

// Collector exports, at each scrape, whether each kind of write has stopped.
func (g *Guard) Collector() k8smetrics.StableCollector { return &stoppedCollector{guard: g} }

type stoppedCollector struct {
	k8smetrics.BaseStableCollector
	guard *Guard
}

func (c *stoppedCollector) DescribeWithStability(ch chan<- *k8smetrics.Desc) {
	for _, k := range kinds {
		ch <- k.stopped
	}
}

func (c *stoppedCollector) CollectWithStability(ch chan<- k8smetrics.Metric) {
	for k := range kinds {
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
