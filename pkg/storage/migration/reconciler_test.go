package migration

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infrav1alpha1 "go.miloapis.com/milo/pkg/apis/infrastructure/v1alpha1"
)

var key = types.NamespacedName{Namespace: "ns", Name: "m"}

const (
	sourceServers      = "etcd-servers"
	destinationServers = "crdb-servers"
	service            = "milo"
	passthrough        = "milo-passthrough"
)

// fakeStores is a source at revision rev and a destination that holds what
// was imported.
type fakeStores struct {
	rev          int64
	floor        int64
	imports      int
	revReads     int
	resets       int
	diffs        []Difference
	preflightErr error
	// importErr fails every import, and hangImport makes each one run until
	// its context ends.
	importErr  error
	hangImport bool
	// syncs are the sides Leases were synced to, in order.
	syncs []string
	// finishes counts the calls to Finish.
	finishes int
}

func (s *fakeStores) Finish(context.Context) (string, error) {
	s.finishes++
	return "removed what the move left", nil
}

func (s *fakeStores) SyncLeasesToDestination(context.Context) error {
	s.syncs = append(s.syncs, "destination")
	return nil
}

func (s *fakeStores) SyncLeasesToSource(context.Context) error {
	s.syncs = append(s.syncs, "source")
	return nil
}

func (s *fakeStores) SourceRevision(context.Context) (int64, error) {
	s.revReads++
	return s.rev, nil
}

func (s *fakeStores) ImportedFloor(context.Context) (int64, bool, error) {
	return s.floor, s.floor != 0, nil
}

func (s *fakeStores) Import(ctx context.Context, _, floor int64) error {
	s.imports++
	if s.hangImport {
		<-ctx.Done()
		return ctx.Err()
	}
	if s.importErr != nil {
		return s.importErr
	}
	s.floor = floor
	return nil
}

func (s *fakeStores) Compare(context.Context, int64) (int, []Difference, error) {
	return 3, s.diffs, nil
}

func (s *fakeStores) Preflight(context.Context) (string, error) { return "3 objects", s.preflightErr }

func (s *fakeStores) Reset(context.Context) error {
	s.resets++
	s.floor = 0
	return nil
}

// fakeServers are each Deployment's servers, named after it, as pods are.
// fakeServers plays API servers, which report writes stopped once their
// mode rejects them and none is under way.
type fakeServers map[string][]ServerState

func (s fakeServers) States(_ context.Context, d types.NamespacedName) ([]ServerState, error) {
	states := slices.Clone(s[d.Name])
	for i := range states {
		states[i].Name = d.Name + "-" + states[i].Name
		states[i].WritesStopped = states[i].ReadOnly && states[i].WritesInFlight == 0
		states[i].LeaseWritesStopped = !states[i].LeaseWrites && states[i].LeaseWritesInFlight == 0
	}
	return states, nil
}

// Listening names the Deployment's servers until a test removes them, as a
// server stops listening during its shutdown.
func (s fakeServers) Listening(_ context.Context, d types.NamespacedName) ([]string, error) {
	var names []string
	for _, state := range s[d.Name] {
		names = append(names, d.Name+"-"+state.Name)
	}
	return names, nil
}

// racedServers report every server read-only with no write under way, yet
// writes not stopped, as a scrape can that reads those two on either side of
// a write that starts just before the mode changes.
type racedServers struct{ fakeServers }

func (s racedServers) States(ctx context.Context, d types.NamespacedName) ([]ServerState, error) {
	states, err := s.fakeServers.States(ctx, d)
	for i := range states {
		states[i].WritesStopped, states[i].LeaseWritesStopped = false, false
	}
	return states, err
}

// readOnly returns n read-only servers that serve from storage, which the
// fixture's move names "etcd" for its source and "cockroachdb" for its
// destination.
func readOnly(n int, storage string) []ServerState {
	states := make([]ServerState, n)
	for i := range states {
		states[i] = ServerState{Name: fmt.Sprint(i), ReadOnly: true, Version: "v1", EtcdPrefix: "/datum-core", Storage: storage}
	}
	return states
}

type fixture struct {
	r       *StorageMigrationReconciler
	client  client.Client
	stores  *fakeStores
	servers fakeServers
	done    bool
}

// serverLabels are each Deployment's pod labels, shaped like production's:
// both share the name, which the Services select, and differ in one more.
var serverLabels = map[string]map[string]string{
	sourceServers:      {"app.kubernetes.io/name": "milo-apiserver", "app.kubernetes.io/part-of": "milo-control-plane"},
	destinationServers: {"app.kubernetes.io/name": "milo-apiserver", "app.kubernetes.io/instance": destinationServers},
}

func deployment(name string, replicas int32) *appsv1.Deployment {
	labels := maps.Clone(serverLabels[name])
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: name, Generation: 1},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To(replicas),
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}},
		},
	}
}

// newFixture is a StorageMigration between three etcd-backed servers and a
// scaled-down CockroachDB-backed Deployment, with two Services that select
// the servers by the name both share.
func newFixture(t *testing.T, change func(*infrav1alpha1.StorageMigration)) *fixture {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, infrav1alpha1.AddToScheme(scheme))
	m := &infrav1alpha1.StorageMigration{
		ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name, Generation: 1},
		Spec: infrav1alpha1.StorageMigrationSpec{
			Source: infrav1alpha1.StorageMigrationEndpoint{
				Type: infrav1alpha1.StorageTypeEtcd, DeploymentRef: infrav1alpha1.ObjectReference{Name: sourceServers},
			},
			Destination: infrav1alpha1.StorageMigrationEndpoint{
				Type: infrav1alpha1.StorageTypeCockroachDB, DeploymentRef: infrav1alpha1.ObjectReference{Name: destinationServers},
			},
			ServiceRefs:    []infrav1alpha1.ObjectReference{{Name: service}, {Name: passthrough}},
			RevisionBuffer: 1000,
		},
		Status: infrav1alpha1.StorageMigrationStatus{SourceMode: infrav1alpha1.StorageModeReadWrite, DestinationMode: infrav1alpha1.StorageModeReadOnly},
	}
	if change != nil {
		change(m)
	}
	objects := []client.Object{
		m,
		deployment(sourceServers, 3),
		deployment(destinationServers, 0),
	}
	for _, name := range []string{service, passthrough} {
		objects = append(objects, &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: name},
			Spec:       corev1.ServiceSpec{Selector: map[string]string{"app.kubernetes.io/name": "milo-apiserver"}},
		})
	}
	for i := range 3 {
		objects = append(objects, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Namespace: key.Namespace, Name: fmt.Sprintf("%s-%d", sourceServers, i), Labels: serverLabels[sourceServers],
		}})
	}
	source := objects[1].(*appsv1.Deployment)
	source.Status = appsv1.DeploymentStatus{ObservedGeneration: 1, Replicas: 3, UpdatedReplicas: 3, ReadyReplicas: 3}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithStatusSubresource(m).Build()
	f := &fixture{client: c, stores: &fakeStores{rev: 500}, servers: fakeServers{sourceServers: readOnly(3, "etcd")}}
	layout, err := NewEtcdLayout("/datum-core")
	require.NoError(t, err)
	f.r = &StorageMigrationReconciler{
		Reader: c, Client: c, Stores: f.stores, Servers: f.servers, EtcdLayout: layout, ServerPoll: time.Second, Done: func() { f.done = true },
	}
	return f
}

func (f *fixture) reconcile(t *testing.T) (reconcile.Result, error) {
	t.Helper()
	return f.r.Reconcile(t.Context(), reconcile.Request{NamespacedName: key})
}

func (f *fixture) get(t *testing.T) *infrav1alpha1.StorageMigration {
	t.Helper()
	m := &infrav1alpha1.StorageMigration{}
	require.NoError(t, f.client.Get(t.Context(), key, m))
	return m
}

func (f *fixture) condition(t *testing.T, condition string) *metav1.Condition {
	t.Helper()
	return meta.FindStatusCondition(f.get(t).Status.Conditions, condition)
}

// requireFails reconciles, and requires the move to stop for an operator
// with condition failed and naming want.
func (f *fixture) requireFails(t *testing.T, condition, want string) {
	t.Helper()
	_, err := f.reconcile(t)
	require.ErrorIs(t, err, reconcile.TerminalError(nil))
	c := f.condition(t, condition)
	require.Equal(t, metav1.ConditionFalse, c.Status)
	require.Contains(t, c.Message, want)
}

func (f *fixture) deployment(t *testing.T, name string) *appsv1.Deployment {
	t.Helper()
	d := &appsv1.Deployment{}
	require.NoError(t, f.client.Get(t.Context(), types.NamespacedName{Namespace: key.Namespace, Name: name}, d))
	return d
}

// startDestination plays the Deployment controller: the destination's n
// servers become ready, and read-only.
func (f *fixture) startDestination(t *testing.T, n int32) {
	t.Helper()
	d := f.deployment(t, destinationServers)
	d.Status = appsv1.DeploymentStatus{ObservedGeneration: d.Generation, UpdatedReplicas: n, ReadyReplicas: n}
	require.NoError(t, f.client.Status().Update(t.Context(), d))
	f.servers[destinationServers] = readOnly(int(n), "cockroachdb")
}

// requireSelectors checks every Service selects want.
func (f *fixture) requireSelectors(t *testing.T, want map[string]string) {
	t.Helper()
	for _, name := range []string{service, passthrough} {
		svc := &corev1.Service{}
		require.NoError(t, f.client.Get(t.Context(), types.NamespacedName{Namespace: key.Namespace, Name: name}, svc))
		require.Equal(t, want, svc.Spec.Selector, name)
	}
}

// scaleSource sets the source Deployment's replicas, as Drain does.
func (f *fixture) scaleSource(t *testing.T, replicas int32) {
	t.Helper()
	d := f.deployment(t, sourceServers)
	d.Spec.Replicas = &replicas
	require.NoError(t, f.client.Update(t.Context(), d))
}

// stopSource plays the ReplicaSet controller: the source's servers go.
func (f *fixture) stopSource(t *testing.T) {
	t.Helper()
	require.NoError(t, f.client.DeleteAllOf(t.Context(), &corev1.Pod{}, client.InNamespace(key.Namespace), client.MatchingLabels(serverLabels[sourceServers])))
	delete(f.servers, sourceServers)
}

// followModes plays the servers: each takes the mode the status gives its
// side.
func (f *fixture) followModes(t *testing.T) {
	t.Helper()
	m := f.get(t)
	for deployment, mode := range map[string]infrav1alpha1.StorageMode{sourceServers: m.Status.SourceMode, destinationServers: m.Status.DestinationMode} {
		for i := range f.servers[deployment] {
			f.servers[deployment][i].ReadOnly = mode != infrav1alpha1.StorageModeReadWrite
			f.servers[deployment][i].LeaseWrites = mode != infrav1alpha1.StorageModeReadOnly
		}
	}
}

// done reports whether phase's condition is True.
func done(m *infrav1alpha1.StorageMigration, phase infrav1alpha1.StorageMigrationPhase) bool {
	return meta.IsStatusConditionTrue(m.Status.Conditions, string(phase))
}

// doneThrough marks every phase before and including last done, with what
// ReadOnly and Copy record.
func doneThrough(last infrav1alpha1.StorageMigrationPhase) func(*infrav1alpha1.StorageMigration) {
	return func(m *infrav1alpha1.StorageMigration) {
		for _, phase := range infrav1alpha1.StorageMigrationPhases {
			meta.SetStatusCondition(&m.Status.Conditions, metav1.Condition{Type: string(phase), Status: metav1.ConditionTrue, Reason: "Done"})
			switch phase {
			case infrav1alpha1.PhaseReadOnly:
				m.Status.SourceMode, m.Status.Revision = infrav1alpha1.StorageModeReadOnlyExceptLeases, 500
			case infrav1alpha1.PhaseCopy:
				m.Status.RevisionFloor = 1500
			case infrav1alpha1.PhaseSwitch:
				m.Status.SourceMode, m.Status.DestinationMode = infrav1alpha1.StorageModeReadOnly, infrav1alpha1.StorageModeReadOnlyExceptLeases
			}
			if phase == last {
				return
			}
		}
	}
}

func TestReconcileRunsEveryPhase(t *testing.T) {
	f := newFixture(t, nil)
	f.startDestination(t, 3)
	for range 20 {
		_, err := f.reconcile(t)
		require.NoError(t, err)
		if f.done {
			break
		}
		if *f.deployment(t, sourceServers).Spec.Replicas == 0 {
			f.stopSource(t)
		}
		f.followModes(t)
	}
	require.True(t, f.done)
	m := f.get(t)
	for _, phase := range infrav1alpha1.StorageMigrationPhases {
		require.True(t, done(m, phase), phase)
	}
	require.True(t, meta.IsStatusConditionTrue(m.Status.Conditions, infrav1alpha1.ConditionReady))
	require.Len(t, m.Status.Servers, 6, "the source's and the destination's servers, as last read")
	for _, server := range m.Status.Servers {
		if server.Deployment == destinationServers {
			require.False(t, server.ReadOnly, "AllowWrites waited for %s to take writes", server.Name)
		}
	}
	require.Equal(t, infrav1alpha1.StorageModeReadOnly, m.Status.SourceMode)
	require.Equal(t, infrav1alpha1.StorageModeReadWrite, m.Status.DestinationMode)
	require.Equal(t, int64(500), m.Status.Revision)
	require.Equal(t, int64(1500), m.Status.RevisionFloor)
	require.Equal(t, int32(3), m.Status.SourceReplicas)
	require.Equal(t, 1, f.stores.imports)
	require.Equal(t, 1, f.stores.finishes)
	require.Equal(t, int32(3), *f.deployment(t, destinationServers).Spec.Replicas)
	require.Equal(t, int32(0), *f.deployment(t, sourceServers).Spec.Replicas)
	f.requireSelectors(t, serverLabels[destinationServers])
	pods := &corev1.PodList{}
	require.NoError(t, f.client.List(t.Context(), pods, client.InNamespace(key.Namespace)))
	require.Empty(t, pods.Items)
}

// ReadOnly records the source's revision only once no source server accepts
// writes or has one under way.
func TestReconcileWaitsForQuietServers(t *testing.T) {
	f := newFixture(t, doneThrough(infrav1alpha1.PhasePreflight))
	f.servers[sourceServers] = []ServerState{{Name: "a", ReadOnly: true}, {Name: "b", ReadOnly: true, WritesInFlight: 1}}
	res, err := f.reconcile(t)
	require.NoError(t, err)
	require.Equal(t, time.Second, res.RequeueAfter)
	m := f.get(t)
	require.Equal(t, []infrav1alpha1.StorageMigrationServer{
		{Name: sourceServers + "-a", Deployment: sourceServers, ReadOnly: true},
		{Name: sourceServers + "-b", Deployment: sourceServers, ReadOnly: true, WritesInFlight: 1},
	}, m.Status.Servers, "the status shows which server holds the phase up")
	require.Equal(t, infrav1alpha1.StorageModeReadOnlyExceptLeases, m.Status.SourceMode)
	require.Zero(t, m.Status.Revision)
	require.Zero(t, f.stores.revReads)

	f.servers[sourceServers] = readOnly(2, "etcd")
	_, err = f.reconcile(t)
	require.NoError(t, err)
	require.Equal(t, int64(500), f.get(t).Status.Revision)
}

// ReadOnly and Switch go by whether each server reports its writes stopped,
// not by its mode and writes under way, which one scrape can read apart.
func TestReconcileWaitsForWritesStopped(t *testing.T) {
	t.Run("ReadOnly", func(t *testing.T) {
		f := newFixture(t, doneThrough(infrav1alpha1.PhasePreflight))
		f.r.Servers = racedServers{f.servers}
		res, err := f.reconcile(t)
		require.NoError(t, err)
		require.Equal(t, time.Second, res.RequeueAfter)
		require.Zero(t, f.get(t).Status.Revision)
		require.Zero(t, f.stores.revReads)
	})
	t.Run("Switch", func(t *testing.T) {
		f := newFixture(t, doneThrough(infrav1alpha1.PhaseStart))
		f.startDestination(t, 3)
		f.r.Servers = racedServers{f.servers}
		_, err := f.reconcile(t)
		require.NoError(t, err)
		require.Equal(t, infrav1alpha1.StorageModeReadOnly, f.get(t).Status.SourceMode)
		res, err := f.reconcile(t)
		require.NoError(t, err)
		require.Equal(t, time.Second, res.RequeueAfter)
		require.Empty(t, f.stores.syncs, "the source's Leases were synced before its Lease writes stopped")
		require.Equal(t, infrav1alpha1.StorageModeReadOnly, f.get(t).Status.DestinationMode)
	})
}

// A ReadOnly phase that recorded the revision before it stopped keeps it,
// though the source's revision has moved since.
func TestReconcileKeepsTheRecordedRevision(t *testing.T) {
	f := newFixture(t, func(m *infrav1alpha1.StorageMigration) {
		doneThrough(infrav1alpha1.PhasePreflight)(m)
		m.Status.Revision = 400
	})
	_, err := f.reconcile(t)
	require.NoError(t, err)
	m := f.get(t)
	require.True(t, done(m, infrav1alpha1.PhaseReadOnly))
	require.Equal(t, int64(400), m.Status.Revision)
	require.Zero(t, f.stores.revReads)
}

// A Copy phase that imported before it stopped compares the copy instead of
// importing again.
func TestReconcileDoesNotImportTwice(t *testing.T) {
	f := newFixture(t, doneThrough(infrav1alpha1.PhaseReadOnly))
	f.stores.floor = 1500
	_, err := f.reconcile(t)
	require.NoError(t, err)
	require.True(t, done(f.get(t), infrav1alpha1.PhaseCopy))
	require.Zero(t, f.stores.imports)
}

// A copy that doesn't match fails its phase and waits for an operator, who
// retries it by changing the spec.
func TestReconcileStopsForAnOperator(t *testing.T) {
	f := newFixture(t, doneThrough(infrav1alpha1.PhaseReadOnly))
	f.stores.diffs = []Difference{{Project: "p", Key: "/a", Source: 7}}
	f.requireFails(t, string(infrav1alpha1.PhaseCopy), `project "p" key "/a": missing from the copy`)

	f.stores.diffs = nil
	_, err := f.reconcile(t)
	require.NoError(t, err)
	require.False(t, done(f.get(t), infrav1alpha1.PhaseCopy), "the failed phase ran again without an operator")

	m := f.get(t)
	m.Generation++
	require.NoError(t, f.client.Update(t.Context(), m))
	_, err = f.reconcile(t)
	require.NoError(t, err)
	require.True(t, done(f.get(t), infrav1alpha1.PhaseCopy))
	require.Equal(t, 1, f.stores.imports)
}

// A new StorageMigration first gets the modes servers start in, even behind
// a gate.
func TestReconcileSetsTheStartingModes(t *testing.T) {
	f := newFixture(t, func(m *infrav1alpha1.StorageMigration) {
		m.Status = infrav1alpha1.StorageMigrationStatus{}
		m.Spec.Gates = []infrav1alpha1.StorageMigrationPhase{infrav1alpha1.PhaseReadOnly}
	})
	_, err := f.reconcile(t)
	require.NoError(t, err)
	m := f.get(t)
	require.Equal(t, infrav1alpha1.StorageModeReadWrite, m.Status.SourceMode)
	require.Equal(t, infrav1alpha1.StorageModeReadOnly, m.Status.DestinationMode)
	require.Empty(t, m.Status.Conditions)
}

func TestReconcileWaitsAtAGate(t *testing.T) {
	f := newFixture(t, func(m *infrav1alpha1.StorageMigration) {
		m.Spec.Gates = []infrav1alpha1.StorageMigrationPhase{infrav1alpha1.PhaseReadOnly}
	})
	res, err := f.reconcile(t)
	require.NoError(t, err)
	require.Zero(t, res)
	m := f.get(t)
	require.Equal(t, infrav1alpha1.StorageModeReadWrite, m.Status.SourceMode)
	require.False(t, done(m, infrav1alpha1.PhaseReadOnly))
}

// Start scales the destination to the source's replicas and waits until they
// are ready and read-only.
func TestReconcileStartWaitsForTheDestination(t *testing.T) {
	f := newFixture(t, doneThrough(infrav1alpha1.PhaseCopy))
	res, err := f.reconcile(t)
	require.NoError(t, err)
	require.Equal(t, time.Second, res.RequeueAfter)
	require.Equal(t, int32(3), *f.deployment(t, destinationServers).Spec.Replicas)
	require.False(t, done(f.get(t), infrav1alpha1.PhaseStart))

	f.startDestination(t, 3)
	f.servers[destinationServers][1].ReadOnly = false
	res, err = f.reconcile(t)
	require.NoError(t, err)
	require.Equal(t, time.Second, res.RequeueAfter)

	f.servers[destinationServers] = readOnly(3, "cockroachdb")
	_, err = f.reconcile(t)
	require.NoError(t, err)
	require.True(t, done(f.get(t), infrav1alpha1.PhaseStart))
}

// Drain scales the source to no servers and waits until none takes new
// requests, not until they exit.
func TestReconcileDrainWaitsForTheSourceToStopListening(t *testing.T) {
	f := newFixture(t, doneThrough(infrav1alpha1.PhaseSwitch))
	res, err := f.reconcile(t)
	require.NoError(t, err)
	require.Equal(t, time.Second, res.RequeueAfter)
	require.Equal(t, int32(0), *f.deployment(t, sourceServers).Spec.Replicas)
	require.False(t, done(f.get(t), infrav1alpha1.PhaseDrain))

	delete(f.servers, sourceServers)
	_, err = f.reconcile(t)
	require.NoError(t, err)
	require.True(t, done(f.get(t), infrav1alpha1.PhaseDrain))
}

// Switch waits until SourceWatchHold after writes stopped, so watches on the
// source's servers get a bookmark before Lease writes move and the servers
// stop.
func TestReconcileSwitchHoldsTheSourcesWatches(t *testing.T) {
	f := newFixture(t, doneThrough(infrav1alpha1.PhaseStart))
	f.r.SourceWatchHold = time.Hour
	res, err := f.reconcile(t)
	require.NoError(t, err)
	require.Greater(t, res.RequeueAfter, 59*time.Minute)
	m := f.get(t)
	require.False(t, done(m, infrav1alpha1.PhaseSwitch))
	require.NotEqual(t, infrav1alpha1.StorageModeReadOnly, m.Status.SourceMode, "Lease writes stay on the source")

	c := meta.FindStatusCondition(m.Status.Conditions, string(infrav1alpha1.PhaseReadOnly))
	c.LastTransitionTime = metav1.NewTime(time.Now().Add(-time.Hour))
	require.NoError(t, f.client.Status().Update(t.Context(), m))
	_, err = f.reconcile(t)
	require.NoError(t, err)
	require.Equal(t, infrav1alpha1.StorageModeReadOnly, f.get(t).Status.SourceMode)
}

// Finish waits for the source's servers to exit, since they serve watches
// from the source's objects it removes.
func TestReconcileFinishWaitsForTheSourceToExit(t *testing.T) {
	f := newFixture(t, doneThrough(infrav1alpha1.PhaseAllowWrites))
	f.scaleSource(t, 0)
	res, err := f.reconcile(t)
	require.NoError(t, err)
	require.Equal(t, time.Second, res.RequeueAfter)
	require.Zero(t, f.stores.finishes)

	f.stopSource(t)
	_, err = f.reconcile(t)
	require.NoError(t, err)
	require.Equal(t, 1, f.stores.finishes)
	require.Equal(t, "removed what the move left", f.condition(t, string(infrav1alpha1.PhaseFinish)).Message)
}

// Finish stops for an operator when the source's servers were scaled back up.
func TestReconcileFinishRefusesASourceScaledBack(t *testing.T) {
	f := newFixture(t, doneThrough(infrav1alpha1.PhaseAllowWrites))
	f.requireFails(t, string(infrav1alpha1.PhaseFinish), "3 of the source's servers are back")
	require.Zero(t, f.stores.finishes)
}

// Deployments that select each other's pods would let Drain stop the
// destination, so the move stops for an operator.
func TestReconcileRefusesOverlappingDeployments(t *testing.T) {
	f := newFixture(t, doneThrough(infrav1alpha1.PhaseCopy))
	d := f.deployment(t, destinationServers)
	d.Spec.Template.Labels = maps.Clone(serverLabels[sourceServers])
	d.Spec.Selector.MatchLabels = maps.Clone(serverLabels[sourceServers])
	require.NoError(t, f.client.Update(t.Context(), d))
	f.requireFails(t, string(infrav1alpha1.PhaseStart), "select each other's pods")
}

// Check fails once the source's revision reaches the floor, since a client
// could then hold a revision the destination could also issue.
func TestReconcileChecksTheFloor(t *testing.T) {
	f := newFixture(t, doneThrough(infrav1alpha1.PhaseDrain))
	f.stores.rev = 1500
	f.requireFails(t, string(infrav1alpha1.PhaseCheck), "reached the floor")
}

// Preflight checks the source's servers agree with each other and with the
// move on their version and etcd prefix, that they serve from the move's
// source storage, that the source isn't rolling out, and that etcd was backed
// up recently.
func TestReconcilePreflight(t *testing.T) {
	for name, tc := range map[string]struct {
		servers      []ServerState
		replicas     int32
		backup       time.Duration
		preflightErr error
		want         string
	}{
		"passes":              {servers: readOnly(2, "etcd")},
		"another prefix":      {servers: []ServerState{{Name: "a", Version: "v1", EtcdPrefix: "/registry", Storage: "etcd"}}, want: `etcd prefix "/registry"`},
		"mixed versions":      {servers: []ServerState{{Name: "a", Version: "v1", EtcdPrefix: "/datum-core", Storage: "etcd"}, {Name: "b", Version: "v2", EtcdPrefix: "/datum-core", Storage: "etcd"}}, want: "runs version v2"},
		"swapped Deployments": {servers: readOnly(2, "cockroachdb"), want: "serves from cockroachdb, and this move's source is Etcd"},
		"no storage label":    {servers: readOnly(2, ""), want: "doesn't report the storage it serves from"},
		"rolling out":         {servers: readOnly(2, "etcd"), replicas: 4, want: "is rolling out"},
		"an old backup":       {servers: readOnly(2, "etcd"), backup: 2 * time.Hour, want: "no Job of CronJob etcd-system/etcd-backup completed"},
		"stores say no":       {servers: readOnly(2, "etcd"), preflightErr: needsOperator("CockroachDB isn't empty"), want: "CockroachDB isn't empty"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, func(m *infrav1alpha1.StorageMigration) {
				m.Spec.EtcdBackup = &infrav1alpha1.StorageMigrationBackup{Namespace: "etcd-system", CronJobName: "etcd-backup", MaxAge: metav1.Duration{Duration: time.Hour}}
			})
			f.servers[sourceServers] = tc.servers
			f.stores.preflightErr = tc.preflightErr
			if tc.replicas != 0 {
				d := f.deployment(t, sourceServers)
				d.Status.Replicas = tc.replicas
				require.NoError(t, f.client.Status().Update(t.Context(), d))
			}
			completed := metav1.NewTime(time.Now().Add(-cmp.Or(tc.backup, time.Minute)))
			require.NoError(t, f.client.Create(t.Context(), &batchv1.Job{
				ObjectMeta: metav1.ObjectMeta{Namespace: "etcd-system", Name: "manual", OwnerReferences: []metav1.OwnerReference{
					{APIVersion: "batch/v1", Kind: "CronJob", Name: "etcd-backup", UID: "u"},
				}},
				Status: batchv1.JobStatus{CompletionTime: &completed, Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}},
			}))

			if tc.want != "" {
				f.requireFails(t, string(infrav1alpha1.PhasePreflight), tc.want)
				require.Equal(t, infrav1alpha1.StorageModeReadWrite, f.get(t).Status.SourceMode, "a failed preflight leaves writes alone")
				return
			}
			_, err := f.reconcile(t)
			require.NoError(t, err)
			c := f.condition(t, string(infrav1alpha1.PhasePreflight))
			require.Equal(t, metav1.ConditionTrue, c.Status)
			require.Equal(t, "3 objects", c.Message)
		})
	}
}

// Start refuses destination servers on another version than the source's.
func TestReconcileStartChecksTheVersion(t *testing.T) {
	f := newFixture(t, doneThrough(infrav1alpha1.PhaseCopy))
	f.startDestination(t, 3)
	f.servers[destinationServers][2].Version = "v2"
	f.requireFails(t, string(infrav1alpha1.PhaseStart), "runs version v2")
}

// Start refuses destination servers that serve from the source's storage, as
// they do when the move names the wrong Deployment.
func TestReconcileStartChecksTheStorage(t *testing.T) {
	f := newFixture(t, doneThrough(infrav1alpha1.PhaseCopy))
	f.startDestination(t, 3)
	f.servers[destinationServers][1].Storage = "etcd"
	f.requireFails(t, string(infrav1alpha1.PhaseStart), "serves from etcd, and this move's destination is CockroachDB")
}

// An abort before Switch makes the source read-write again, stops the
// destination's servers and removes its copy.
func TestReconcileAbortsBeforeSwitch(t *testing.T) {
	f := newFixture(t, func(m *infrav1alpha1.StorageMigration) {
		doneThrough(infrav1alpha1.PhaseStart)(m)
		m.Spec.Abort = true
	})
	f.startDestination(t, 3)
	d := f.deployment(t, destinationServers)
	d.Spec.Replicas = ptr.To(int32(3))
	require.NoError(t, f.client.Update(t.Context(), d))
	require.NoError(t, f.client.Create(t.Context(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace: key.Namespace, Name: destinationServers + "-0", Labels: serverLabels[destinationServers],
	}}))

	res, err := f.reconcile(t)
	require.NoError(t, err)
	require.Equal(t, time.Second, res.RequeueAfter, "a destination server is still stopping")
	m := f.get(t)
	require.Equal(t, infrav1alpha1.StorageModeReadWrite, m.Status.SourceMode)
	require.Equal(t, int32(0), *f.deployment(t, destinationServers).Spec.Replicas)
	require.Zero(t, f.stores.resets)

	require.NoError(t, f.client.DeleteAllOf(t.Context(), &corev1.Pod{}, client.InNamespace(key.Namespace), client.MatchingLabels(serverLabels[destinationServers])))
	res, err = f.reconcile(t)
	require.NoError(t, err)
	require.Equal(t, time.Second, res.RequeueAfter, "the source's servers are still read-only")
	require.Zero(t, f.stores.resets)

	f.followModes(t)
	_, err = f.reconcile(t)
	require.NoError(t, err)
	require.True(t, meta.IsStatusConditionTrue(f.get(t).Status.Conditions, infrav1alpha1.ConditionAborted))
	require.Equal(t, 1, f.stores.resets)
	require.True(t, f.done)
}

// A Start whose servers aren't ready within StartTimeout aborts on its own,
// so writes don't stay frozen until an operator steps in.
func TestReconcileAbortsWhenStartTimesOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t, func(m *infrav1alpha1.StorageMigration) {
			doneThrough(infrav1alpha1.PhaseCopy)(m)
			m.Spec.StartTimeout = metav1.Duration{Duration: 5 * time.Minute}
		})
		_, err := f.reconcile(t)
		require.NoError(t, err)
		require.Equal(t, metav1.ConditionUnknown, f.condition(t, string(infrav1alpha1.PhaseStart)).Status)

		time.Sleep(4 * time.Minute)
		_, err = f.reconcile(t)
		require.NoError(t, err)
		require.Equal(t, int32(3), *f.deployment(t, destinationServers).Spec.Replicas, "Start is still waiting")

		time.Sleep(2 * time.Minute)
		_, err = f.reconcile(t)
		require.NoError(t, err)
		require.Equal(t, infrav1alpha1.StorageModeReadWrite, f.get(t).Status.SourceMode)
		require.Equal(t, int32(0), *f.deployment(t, destinationServers).Spec.Replicas)

		f.followModes(t)
		_, err = f.reconcile(t)
		require.NoError(t, err)
		aborted := f.condition(t, infrav1alpha1.ConditionAborted)
		require.Equal(t, metav1.ConditionTrue, aborted.Status)
		require.Equal(t, "StartTimedOut", aborted.Reason)
		require.Equal(t, 1, f.stores.resets)
		require.True(t, f.done)
	})
}

// A Copy that keeps failing, or that hangs, aborts on its own at CopyTimeout,
// so writes don't stay frozen until etcd compacts the revision it reads.
func TestReconcileAbortsWhenCopyTimesOut(t *testing.T) {
	for name, hang := range map[string]bool{"keeps failing": false, "hangs": true} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFixture(t, func(m *infrav1alpha1.StorageMigration) {
					doneThrough(infrav1alpha1.PhaseReadOnly)(m)
					m.Spec.CopyTimeout = metav1.Duration{Duration: 5 * time.Minute}
				})
				f.stores.importErr = errors.New("message size 30 MiB bigger than maximum allowed message size 16 MiB")
				f.stores.hangImport = hang
				if hang {
					_, err := f.reconcile(t)
					require.ErrorIs(t, err, context.DeadlineExceeded, "the import is canceled at the timeout")
				} else {
					for range 4 {
						_, err := f.reconcile(t)
						require.ErrorContains(t, err, "message size")
						require.Equal(t, metav1.ConditionUnknown, f.condition(t, string(infrav1alpha1.PhaseCopy)).Status)
						time.Sleep(time.Minute)
					}
					require.Equal(t, infrav1alpha1.StorageModeReadOnlyExceptLeases, f.get(t).Status.SourceMode, "Copy is still retrying")
					time.Sleep(2 * time.Minute)
				}

				_, err := f.reconcile(t)
				require.NoError(t, err)
				require.Equal(t, infrav1alpha1.StorageModeReadWrite, f.get(t).Status.SourceMode)
				f.followModes(t)
				_, err = f.reconcile(t)
				require.NoError(t, err)
				aborted := f.condition(t, infrav1alpha1.ConditionAborted)
				require.Equal(t, metav1.ConditionTrue, aborted.Status)
				require.Equal(t, "CopyTimedOut", aborted.Reason)
				require.True(t, f.done)
			})
		})
	}
}

// leaseWriters sets whether each of deployment's servers accepts Lease
// writes, and how many it has under way.
func (f *fixture) leaseWriters(deployment string, accept bool, inFlight int64) {
	for i := range f.servers[deployment] {
		f.servers[deployment][i].LeaseWrites, f.servers[deployment][i].LeaseWritesInFlight = accept, inFlight
	}
}

// Switch stops the source's Lease writes, then starts the destination's,
// then moves the Services, each once the servers report the step before.
func TestReconcileSwitchHandsLeasesOver(t *testing.T) {
	f := newFixture(t, doneThrough(infrav1alpha1.PhaseStart))
	f.startDestination(t, 3)
	f.leaseWriters(sourceServers, true, 0)
	step := func() *infrav1alpha1.StorageMigration {
		t.Helper()
		_, err := f.reconcile(t)
		require.NoError(t, err)
		return f.get(t)
	}
	shared := map[string]string{"app.kubernetes.io/name": "milo-apiserver"}

	m := step()
	require.Equal(t, infrav1alpha1.StorageModeReadOnly, m.Status.SourceMode)
	require.Equal(t, infrav1alpha1.StorageModeReadOnly, m.Status.DestinationMode, "the source's servers still take Lease writes")

	f.leaseWriters(sourceServers, false, 1)
	m = step()
	require.Equal(t, infrav1alpha1.StorageModeReadOnly, m.Status.DestinationMode, "a Lease write is still under way on the source")
	require.Empty(t, f.stores.syncs)

	f.leaseWriters(sourceServers, false, 0)
	m = step()
	require.Equal(t, []string{"destination"}, f.stores.syncs, "the source's final Leases reach the destination before it takes Lease writes")
	require.Equal(t, infrav1alpha1.StorageModeReadOnlyExceptLeases, m.Status.DestinationMode)
	require.True(t, meta.IsStatusConditionTrue(m.Status.Conditions, infrav1alpha1.ConditionLeasesMoved))
	require.False(t, done(m, infrav1alpha1.PhaseSwitch))
	f.requireSelectors(t, shared)

	f.leaseWriters(destinationServers, true, 0)
	m = step()
	require.True(t, done(m, infrav1alpha1.PhaseSwitch))
	f.requireSelectors(t, serverLabels[destinationServers])
	require.Equal(t, []string{"destination"}, f.stores.syncs, "no sync once the destination takes Lease writes")
}

// An abort during Switch stops the destination's Lease writes, points the
// Services back at the source and syncs the destination's Leases back before
// the source takes writes again.
func TestReconcileAbortsDuringSwitch(t *testing.T) {
	f := newFixture(t, func(m *infrav1alpha1.StorageMigration) {
		doneThrough(infrav1alpha1.PhaseStart)(m)
		m.Status.SourceMode, m.Status.DestinationMode = infrav1alpha1.StorageModeReadOnly, infrav1alpha1.StorageModeReadOnlyExceptLeases
		meta.SetStatusCondition(&m.Status.Conditions, metav1.Condition{Type: infrav1alpha1.ConditionLeasesMoved, Status: metav1.ConditionTrue, Reason: "Synced"})
		m.Spec.Abort = true
	})
	f.startDestination(t, 3)
	f.leaseWriters(destinationServers, true, 0)
	svc := &corev1.Service{}
	require.NoError(t, f.client.Get(t.Context(), types.NamespacedName{Namespace: key.Namespace, Name: service}, svc))
	svc.Spec.Selector = serverLabels[destinationServers]
	require.NoError(t, f.client.Update(t.Context(), svc))

	_, err := f.reconcile(t)
	require.NoError(t, err)
	m := f.get(t)
	require.Equal(t, infrav1alpha1.StorageModeReadOnly, m.Status.DestinationMode)
	require.Equal(t, infrav1alpha1.StorageModeReadOnly, m.Status.SourceMode, "the destination's servers still take Lease writes")
	f.requireSelectors(t, serverLabels[sourceServers])
	require.Empty(t, f.stores.syncs)

	f.followModes(t)
	_, err = f.reconcile(t)
	require.NoError(t, err)
	require.Equal(t, infrav1alpha1.StorageModeReadWrite, f.get(t).Status.SourceMode)
	require.Equal(t, []string{"source"}, f.stores.syncs)

	_, err = f.reconcile(t)
	require.NoError(t, err)
	require.Equal(t, []string{"source"}, f.stores.syncs, "no sync back once the source takes writes")
}

// An abort before the destination took Lease writes leaves the source's
// Leases alone, since the destination's are older.
func TestReconcileAbortsBeforeLeasesMove(t *testing.T) {
	f := newFixture(t, func(m *infrav1alpha1.StorageMigration) {
		doneThrough(infrav1alpha1.PhaseStart)(m)
		m.Spec.Abort = true
	})
	for range 3 {
		_, err := f.reconcile(t)
		require.NoError(t, err)
		f.followModes(t)
	}
	require.Equal(t, infrav1alpha1.StorageModeReadWrite, f.get(t).Status.SourceMode)
	require.Empty(t, f.stores.syncs)
}

// Once Switch is done, an abort changes nothing and says to go back instead.
func TestReconcileRefusesToAbortAfterSwitch(t *testing.T) {
	f := newFixture(t, func(m *infrav1alpha1.StorageMigration) {
		doneThrough(infrav1alpha1.PhaseSwitch)(m)
		m.Spec.Abort = true
	})
	f.requireFails(t, infrav1alpha1.ConditionAborted, "go back")
	require.Equal(t, infrav1alpha1.StorageModeReadOnly, f.get(t).Status.SourceMode)
	require.Zero(t, f.stores.resets)

	_, err := f.reconcile(t)
	require.NoError(t, err, "the refusal isn't repeated until the spec changes")
}

// Start narrows every Service to the source's servers before the
// destination's start, since the Services select both by the name they share.
func TestReconcileStartNarrowsTheServices(t *testing.T) {
	f := newFixture(t, doneThrough(infrav1alpha1.PhaseCopy))
	_, err := f.reconcile(t)
	require.NoError(t, err)
	f.requireSelectors(t, serverLabels[sourceServers])
	require.Equal(t, int32(3), *f.deployment(t, destinationServers).Spec.Replicas)
}

// Preflight refuses a Service that doesn't route to the source's servers, or
// is missing, since Start would change where it routes.
func TestReconcilePreflightChecksTheServices(t *testing.T) {
	for name, change := range map[string]func(*corev1.Service){
		"routes elsewhere": func(s *corev1.Service) { s.Spec.Selector = map[string]string{"app": "other"} },
		"selects nothing":  func(s *corev1.Service) { s.Spec.Selector = nil },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, nil)
			svc := &corev1.Service{}
			require.NoError(t, f.client.Get(t.Context(), types.NamespacedName{Namespace: key.Namespace, Name: passthrough}, svc))
			change(svc)
			require.NoError(t, f.client.Update(t.Context(), svc))
			f.requireFails(t, string(infrav1alpha1.PhasePreflight), "doesn't select the source Deployment")
		})
	}
	f := newFixture(t, func(m *infrav1alpha1.StorageMigration) {
		m.Spec.ServiceRefs = append(m.Spec.ServiceRefs, infrav1alpha1.ObjectReference{Name: "gone"})
	})
	f.requireFails(t, string(infrav1alpha1.PhasePreflight), "Service gone doesn't exist")
}
