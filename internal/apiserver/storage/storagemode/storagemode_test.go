package storagemode

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/apiserver/pkg/storage"
	"k8s.io/apiserver/pkg/storage/storagebackend"
	"k8s.io/apiserver/pkg/storage/storagebackend/factory"
	"k8s.io/client-go/tools/cache"
	k8smetrics "k8s.io/component-base/metrics"

	infrav1alpha1 "go.miloapis.com/milo/pkg/apis/infrastructure/v1alpha1"
)

// countingStorage counts the calls that reach it. Its other methods are nil
// and panic, so the guard must not call them.
type countingStorage struct {
	storage.Interface
	writes, reads int
	duringWrite   func()
}

func (s *countingStorage) Create(context.Context, string, runtime.Object, runtime.Object, uint64) error {
	s.writes++
	if s.duringWrite != nil {
		s.duringWrite()
	}
	return nil
}

func (s *countingStorage) Delete(context.Context, string, runtime.Object, *storage.Preconditions, storage.ValidateObjectFunc, runtime.Object, storage.DeleteOptions) error {
	s.writes++
	return nil
}

func (s *countingStorage) GuaranteedUpdate(context.Context, string, runtime.Object, bool, *storage.Preconditions, storage.UpdateFunc, runtime.Object) error {
	s.writes++
	return nil
}

func (s *countingStorage) Get(context.Context, string, storage.GetOptions, runtime.Object) error {
	s.reads++
	return nil
}

func TestGuardRejectsWritesWhileReadOnly(t *testing.T) {
	ctx := t.Context()
	inner := &countingStorage{}
	guard := &Guard{}
	s := guardedStorage{Interface: inner, guard: guard}
	writes := func() []error {
		return []error{
			s.Create(ctx, "/k", nil, nil, 0),
			s.Delete(ctx, "/k", nil, nil, nil, nil, storage.DeleteOptions{}),
			s.GuaranteedUpdate(ctx, "/k", nil, false, nil, nil, nil),
		}
	}

	for _, err := range writes() {
		require.NoError(t, err)
	}
	guard.SetMode(infrav1alpha1.StorageModeReadOnly)
	for _, err := range writes() {
		require.True(t, apierrors.IsTooManyRequests(err), "%v", err)
	}
	require.NoError(t, s.Get(ctx, "/k", storage.GetOptions{}, nil))
	require.Equal(t, 3, inner.writes)
	require.Equal(t, 1, inner.reads)
	require.Zero(t, guard.inFlight[others].Load())
}

// A write that passed the guard counts as under way until it returns, even
// once the storage is read-only.
func TestGuardCountsWritesInFlight(t *testing.T) {
	guard := &Guard{}
	inner := &countingStorage{}
	inner.duringWrite = func() {
		guard.SetMode(infrav1alpha1.StorageModeReadOnly)
		require.Equal(t, int64(1), guard.inFlight[others].Load())
	}
	require.NoError(t, guardedStorage{Interface: inner, guard: guard}.Create(t.Context(), "/k", nil, nil, 0))
	require.Zero(t, guard.inFlight[others].Load())
}

// Writes stop once the storage is read-only and the last write that passed
// the guard returns, and a scrape shows the same.
func TestGuardReportsWritesStopped(t *testing.T) {
	guard := &Guard{}
	registry := k8smetrics.NewKubeRegistry()
	registry.CustomMustRegister(guard.Collector())
	scraped := func(name string) float64 {
		t.Helper()
		families, err := registry.Gather()
		require.NoError(t, err)
		for _, f := range families {
			if f.GetName() == name {
				return f.GetMetric()[0].GetGauge().GetValue()
			}
		}
		t.Fatalf("%s isn't exported", name)
		return 0
	}

	require.False(t, guard.stopped(others))
	inner := &countingStorage{}
	inner.duringWrite = func() {
		guard.SetMode(infrav1alpha1.StorageModeReadOnlyExceptLeases)
		require.False(t, guard.stopped(others), "a write is under way")
		require.Zero(t, scraped("milo_storage_writes_stopped"))
	}
	require.NoError(t, guardedStorage{Interface: inner, guard: guard}.Create(t.Context(), "/k", nil, nil, 0))
	require.True(t, guard.stopped(others))
	require.Equal(t, 1.0, scraped("milo_storage_writes_stopped"))
	require.Zero(t, scraped("milo_storage_lease_writes_stopped"), "Leases still take writes")

	guard.SetMode(infrav1alpha1.StorageModeReadOnly)
	require.Equal(t, 1.0, scraped("milo_storage_lease_writes_stopped"))
}

// A write the storage still has under way after its caller returned keeps
// writes from counting as stopped.
func TestGuardCountsTheStoragesWrites(t *testing.T) {
	guard := &Guard{}
	var underWay [2]int64
	guard.CountWritesUnderWay(func(leases bool) int64 {
		if leases {
			return underWay[1]
		}
		return underWay[0]
	})
	guard.SetMode(infrav1alpha1.StorageModeReadOnly)
	underWay[0] = 1
	require.False(t, guard.stopped(others))
	require.True(t, guard.stopped(leases))
	underWay[0], underWay[1] = 0, 1
	require.True(t, guard.stopped(others))
	require.False(t, guard.stopped(leases))
}

// While the storage is read-only except for Leases, a Lease's storage takes
// writes and counts them apart from the others, and once it is read-only,
// it rejects them too.
func TestGuardAcceptsLeaseWritesUntilReadOnly(t *testing.T) {
	ctx := t.Context()
	guard := &Guard{}
	guard.SetMode(infrav1alpha1.StorageModeReadOnlyExceptLeases)
	inner := &countingStorage{}
	lease := guardedStorage{Interface: inner, guard: guard, kind: leases}
	inner.duringWrite = func() {
		require.Equal(t, int64(1), guard.inFlight[leases].Load())
		require.Zero(t, guard.inFlight[others].Load())
	}
	require.NoError(t, lease.Create(ctx, "/leases/ns/l", nil, nil, 0))
	require.True(t, apierrors.IsTooManyRequests(guardedStorage{Interface: inner, guard: guard}.Create(ctx, "/k", nil, nil, 0)))
	require.Equal(t, infrav1alpha1.StorageModeReadOnlyExceptLeases, guard.Mode())

	guard.SetMode(infrav1alpha1.StorageModeReadOnly)
	require.True(t, apierrors.IsTooManyRequests(lease.Create(ctx, "/leases/ns/l", nil, nil, 0)))
	require.Equal(t, 1, inner.writes)
	require.Zero(t, guard.inFlight[leases].Load())
}

func migration(sourceMode, destinationMode infrav1alpha1.StorageMode) *infrav1alpha1.StorageMigration {
	return &infrav1alpha1.StorageMigration{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "m", ResourceVersion: "1"},
		Spec: infrav1alpha1.StorageMigrationSpec{
			Source:      infrav1alpha1.StorageMigrationEndpoint{Type: infrav1alpha1.StorageTypeEtcd},
			Destination: infrav1alpha1.StorageMigrationEndpoint{Type: infrav1alpha1.StorageTypeCockroachDB},
		},
		Status: infrav1alpha1.StorageMigrationStatus{SourceMode: sourceMode, DestinationMode: destinationMode},
	}
}

// listWatch lists and watches without streaming lists, so a fake watch needs
// no initial events.
type listWatch struct{ *cache.ListWatch }

func (listWatch) IsWatchListSemanticsUnSupported() bool { return true }

// fakeListWatch lists initial, if any, and hands out w as its watch.
func fakeListWatch(initial *infrav1alpha1.StorageMigration, w watch.Interface) cache.ListerWatcher {
	return listWatch{&cache.ListWatch{
		ListFunc: func(metav1.ListOptions) (runtime.Object, error) {
			list := &infrav1alpha1.StorageMigrationList{ListMeta: metav1.ListMeta{ResourceVersion: "1"}}
			if initial != nil {
				list.Items = append(list.Items, *initial)
			}
			return list, nil
		},
		WatchFunc: func(metav1.ListOptions) (watch.Interface, error) { return w, nil },
	}}
}

func TestFollowRefusesToStartWithoutAMode(t *testing.T) {
	for name, initial := range map[string]*infrav1alpha1.StorageMigration{
		"missing": nil,
		"no mode": migration("", ""),
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				guard := &Guard{}
				err := Follow(t.Context(), fakeListWatch(initial, watch.NewFake()), "ns", "m", infrav1alpha1.StorageTypeEtcd, guard, time.Minute)
				require.Error(t, err)
				require.True(t, guard.ReadOnly())
			})
		})
	}
}

// Each guard follows the mode the status gives its side, and keeps it when the
// StorageMigration gives none or goes away.
func TestFollowAppliesEachSidesMode(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		initial := migration(infrav1alpha1.StorageModeReadWrite, infrav1alpha1.StorageModeReadOnly)
		var watches []*watch.FakeWatcher
		follow := func(side infrav1alpha1.StorageType) *Guard {
			w, guard := watch.NewFake(), &Guard{}
			watches = append(watches, w)
			require.NoError(t, Follow(t.Context(), fakeListWatch(initial, w), "ns", "m", side, guard, time.Minute))
			return guard
		}
		send := func(event func(w *watch.FakeWatcher)) {
			for _, w := range watches {
				event(w)
			}
			synctest.Wait()
		}
		source, destination := follow(infrav1alpha1.StorageTypeEtcd), follow(infrav1alpha1.StorageTypeCockroachDB)
		require.False(t, source.ReadOnly())
		require.True(t, destination.ReadOnly())

		send(func(w *watch.FakeWatcher) {
			w.Modify(migration(infrav1alpha1.StorageModeReadOnly, infrav1alpha1.StorageModeReadWrite))
		})
		require.True(t, source.ReadOnly())
		require.False(t, destination.ReadOnly())

		send(func(w *watch.FakeWatcher) { w.Modify(migration("", "")) })
		require.True(t, source.ReadOnly())
		require.False(t, destination.ReadOnly())

		send(func(w *watch.FakeWatcher) { w.Delete(migration("", "")) })
		require.True(t, source.ReadOnly())
		require.False(t, destination.ReadOnly())
	})
}

// A destination's server that reaches another storage than the move records
// stays read-only and unready, and a source's server follows its mode.
func TestFollowHoldsADestinationOnAnotherStorage(t *testing.T) {
	m := migration(infrav1alpha1.StorageModeReadOnlyExceptLeases, infrav1alpha1.StorageModeReadWrite)
	m.Status.DestinationStorage = "cockroachdb:a"
	follow := func(t infrav1alpha1.StorageType, id string) *Guard {
		guard := &Guard{}
		guard.SetStorageIdentity(id, 0)
		reconcile(guard, t, m)
		return guard
	}
	ready := func(g *Guard) error { return g.StorageCheck().Check(nil) }

	other := follow(infrav1alpha1.StorageTypeCockroachDB, "cockroachdb:b")
	require.Equal(t, infrav1alpha1.StorageModeReadOnly, other.Mode())
	require.ErrorContains(t, ready(other), "reaches storage cockroachdb:b")

	destination := follow(infrav1alpha1.StorageTypeCockroachDB, "cockroachdb:a")
	require.Equal(t, infrav1alpha1.StorageModeReadWrite, destination.Mode())
	require.NoError(t, ready(destination))

	source := follow(infrav1alpha1.StorageTypeEtcd, "etcd:1/datum-core/")
	require.Equal(t, infrav1alpha1.StorageModeReadOnlyExceptLeases, source.Mode())
	require.NoError(t, ready(source))

	m.Status.DestinationStorage = "cockroachdb:b"
	reconcile(other, infrav1alpha1.StorageTypeCockroachDB, m)
	require.Equal(t, infrav1alpha1.StorageModeReadWrite, other.Mode())
	require.NoError(t, ready(other))
}

// Decorate gives Leases' storage the Lease mode, and every other storage the
// mode for the rest.
func TestDecorateKnowsLeaseStorage(t *testing.T) {
	guard := &Guard{}
	guard.SetMode(infrav1alpha1.StorageModeReadOnlyExceptLeases)
	decorate := guard.Decorate(func(*storagebackend.ConfigForResource, string, func(runtime.Object) (string, error),
		func() runtime.Object, func() runtime.Object, storage.AttrFunc, storage.IndexerFuncs, *cache.Indexers,
	) (storage.Interface, factory.DestroyFunc, error) {
		return &countingStorage{}, func() {}, nil
	})
	for gr, accepted := range map[schema.GroupResource]bool{
		{Group: "coordination.k8s.io", Resource: "leases"}: true,
		{Group: "", Resource: "configmaps"}:                false,
	} {
		s, _, err := decorate(&storagebackend.ConfigForResource{GroupResource: gr}, "", nil, nil, nil, nil, nil, nil)
		require.NoError(t, err)
		err = s.Create(t.Context(), "/k", nil, nil, 0)
		require.Equal(t, accepted, err == nil, "%s: %v", gr, err)
	}
}
