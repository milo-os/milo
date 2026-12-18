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

// Each mode rejects its kinds of writes, which count as stopped once none is
// under way in the guard or in the storage. A scrape shows the same.
func TestGuard(t *testing.T) {
	resources := [...]schema.GroupResource{others: {Resource: "configmaps"}, leases: leaseResource}
	readOnlyMetrics := [...]string{others: "milo_storage_read_only", leases: "milo_storage_leases_read_only"}
	stoppedMetrics := [...]string{others: "milo_storage_writes_stopped", leases: "milo_storage_lease_writes_stopped"}
	for _, c := range []struct {
		mode     infrav1alpha1.StorageMode
		readOnly [len(kinds)]bool
	}{
		{infrav1alpha1.StorageModeReadWrite, [...]bool{false, false}},
		{infrav1alpha1.StorageModeReadOnlyExceptLeases, [...]bool{true, false}},
		{infrav1alpha1.StorageModeReadOnly, [...]bool{true, true}},
	} {
		for i := range kinds {
			k := kind(i)
			t.Run(string(c.mode)+"/"+resources[k].Resource, func(t *testing.T) {
				ctx := t.Context()
				guard, inner := &Guard{}, &countingStorage{}
				underWay := map[bool]int64{}
				guard.CountWritesUnderWay(func(l bool) int64 { return underWay[l] })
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
				decorate := guard.Decorate(func(*storagebackend.ConfigForResource, string, func(runtime.Object) (string, error),
					func() runtime.Object, func() runtime.Object, storage.AttrFunc, storage.IndexerFuncs, *cache.Indexers,
				) (storage.Interface, factory.DestroyFunc, error) {
					return inner, func() {}, nil
				})
				s, _, err := decorate(&storagebackend.ConfigForResource{GroupResource: resources[k]}, "", nil, nil, nil, nil, nil, nil)
				require.NoError(t, err)

				inner.duringWrite = func() {
					guard.SetMode(c.mode)
					require.Equal(t, int64(1), guard.inFlight[k].Load())
					require.Zero(t, guard.inFlight[1-k].Load(), "each kind counts apart")
					require.False(t, guard.stopped(k), "a write is under way")
					require.Zero(t, scraped(stoppedMetrics[k]))
				}
				require.NoError(t, s.Create(ctx, "/k", nil, nil, 0), "accepted before the mode changed")
				inner.duringWrite = nil
				guard.applyModeChange(3)
				require.Equal(t, c.mode, guard.Mode())
				require.Equal(t, 3.0, scraped("milo_storage_mode_change"))
				for j := range kinds {
					require.Equal(t, gauge(c.readOnly[j]), scraped(readOnlyMetrics[j]), readOnlyMetrics[j])
					require.Equal(t, gauge(c.readOnly[j]), scraped(stoppedMetrics[j]), stoppedMetrics[j])
				}

				writes := 1
				for _, err := range []error{
					s.Create(ctx, "/k", nil, nil, 0),
					s.Delete(ctx, "/k", nil, nil, nil, nil, storage.DeleteOptions{}),
					s.GuaranteedUpdate(ctx, "/k", nil, false, nil, nil, nil),
				} {
					if c.readOnly[k] {
						require.True(t, apierrors.IsTooManyRequests(err), "%v", err)
					} else {
						require.NoError(t, err)
						writes++
					}
				}
				require.Equal(t, writes, inner.writes)
				require.NoError(t, s.Get(ctx, "/k", storage.GetOptions{}, nil))
				require.Equal(t, 1, inner.reads)
				require.Zero(t, guard.inFlight[k].Load())

				underWay[k == leases] = 1
				require.False(t, guard.stopped(k), "the storage has a write under way")
				underWay[k == leases], underWay[k != leases] = 0, 1
				require.Equal(t, c.readOnly[k], guard.stopped(k), "the storage counts each kind apart")
			})
		}
	}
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
			m := migration(infrav1alpha1.StorageModeReadOnly, infrav1alpha1.StorageModeReadWrite)
			m.Status.ModeChange = 4
			w.Modify(m)
		})
		require.True(t, source.ReadOnly())
		require.False(t, destination.ReadOnly())
		require.Equal(t, int64(4), source.modeChange.Load(), "the change the mode came from")

		send(func(w *watch.FakeWatcher) { w.Modify(migration("", "")) })
		require.Equal(t, int64(4), source.modeChange.Load(), "no mode, so no change taken")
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
