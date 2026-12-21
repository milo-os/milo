package migration

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"go.miloapis.com/milo/internal/apiserver/storage/storagemode"
	infrav1alpha1 "go.miloapis.com/milo/pkg/apis/infrastructure/v1alpha1"
	"go.miloapis.com/milo/pkg/storage/cockroach"
)

var (
	key     = types.NamespacedName{Namespace: "ns", Name: "m"}
	request = reconcile.Request{NamespacedName: key}
)

const (
	sourceServers      = "milo-source"
	destinationServers = "milo-destination"
	service            = "milo"
	passthrough        = "milo-passthrough"
	watchHold          = 10 * time.Second
)

// Both sides' pod labels share the name, which the Services select, and differ
// in one more, as in production.
var (
	shared       = map[string]string{"app.kubernetes.io/name": "milo-apiserver"}
	serverLabels = map[string]map[string]string{
		sourceServers:      {"app.kubernetes.io/name": "milo-apiserver", "app.kubernetes.io/part-of": "milo-control-plane"},
		destinationServers: {"app.kubernetes.io/name": "milo-apiserver", "app.kubernetes.io/instance": destinationServers},
	}
)

// fakeStores is a source at revision rev, which moves by step at each read,
// and a destination that holds what was imported.
type fakeStores struct {
	ids              StorageIDs
	rev, step, floor int64
	// destinationRev is the destination's highest revision above the floor.
	destinationRev int64
	// passes counts PassDestination's raises.
	passes                                             int
	imports, resets, finishes                          int
	diffs                                              []Difference
	changes                                            []string
	leases                                             []cockroach.Object
	presyncs                                           []time.Time
	syncs                                              []string
	preflightErr, importErr, confirmErr, identitiesErr error
	// hangImport and stallSync run until their context ends, and cutGone
	// makes the next sync find the source lost what changed since the cut.
	hangImport, stallSync, cutGone bool
	changesTake, presyncTakes      time.Duration
	duringPresync                  func()
	stalledSync                    func()
	// called checks the servers allow a call that changes a storage.
	called func(call string)
}

func (s *fakeStores) Identities(context.Context) (StorageIDs, error) { return s.ids, s.identitiesErr }
func (s *fakeStores) Bind(StorageIDs, string) Stores                 { return s }
func (s *fakeStores) Confirm(context.Context, StorageIDs) error      { return s.confirmErr }
func (s *fakeStores) ImportedFloor(context.Context) (int64, bool, error) {
	return s.floor, s.floor != 0, nil
}
func (s *fakeStores) Compare(context.Context, int64) (int, []Difference, error) {
	return 3, s.diffs, nil
}
func (s *fakeStores) Preflight(context.Context, int64) (string, error) {
	return "3 objects", s.preflightErr
}
func (s *fakeStores) Reset(context.Context, StorageIDs) error {
	s.resets, s.floor = s.resets+1, 0
	return nil
}

func (s *fakeStores) SourceChanges(context.Context) ([]string, error) {
	time.Sleep(s.changesTake)
	return s.changes, nil
}

func (s *fakeStores) PassDestination(context.Context) error {
	s.called("pass destination")
	s.passes++
	s.rev = max(s.rev, max(s.destinationRev, s.floor)+1)
	return nil
}

func (s *fakeStores) SourceRevision(context.Context, LeaseCut) (int64, error) {
	s.rev += s.step
	return s.rev - s.step, nil
}

func (s *fakeStores) Import(ctx context.Context, _, floor int64, _ StorageIDs) error {
	s.imports++
	switch {
	case s.hangImport:
		<-ctx.Done()
		return ctx.Err()
	case s.importErr != nil:
		return s.importErr
	}
	s.floor = floor
	return nil
}

func (s *fakeStores) PresyncLeases(context.Context) (LeaseCut, error) {
	time.Sleep(s.presyncTakes)
	s.called("presync")
	s.presyncs = append(s.presyncs, time.Now())
	if during := s.duringPresync; during != nil {
		s.duringPresync = nil
		during()
	}
	return LeaseCut{leases: s.leases}, nil
}

func (s *fakeStores) SyncLeaseChanges(ctx context.Context, _ LeaseCut) error {
	switch {
	case s.cutGone:
		s.cutGone = false
		return errCutGone
	case s.stallSync || s.stalledSync != nil:
		if during := s.stalledSync; during != nil {
			s.stalledSync = nil
			during()
		}
		<-ctx.Done()
		return ctx.Err()
	}
	s.called("sync")
	s.syncs = append(s.syncs, "destination")
	return nil
}

func (s *fakeStores) SyncLeasesToSource(context.Context) error {
	s.called("sync back")
	s.syncs = append(s.syncs, "source")
	return nil
}

func (s *fakeStores) Finish(context.Context, StorageIDs) (string, error) {
	s.called("finish")
	s.finishes++
	return "removed what the move left", nil
}

// fakeServers are each Deployment's servers as they are.
type fakeServers struct {
	states map[string][]ServerState
	// silent is the Deployment whose servers' metrics don't answer.
	silent string
	// held are the servers that don't follow their modes, each for as many
	// steps as it maps to, or for good at -1.
	held map[string]int
	// starting are the servers that aren't ready and don't answer, as one
	// does while it waits for a mode to start with.
	starting map[string]bool
	// stopping are the scaled-down destination's servers, which still listen
	// for as many steps as stoppingSteps, as through their shutdown delay.
	stopping      []string
	stoppingSteps int
	// lingering is a source server from before that is shutting down and
	// refuses connections, for as many steps as lingeringSteps. It isn't
	// ready, so the Services don't route to it.
	lingering      string
	lingeringSteps int
}

func (s *fakeServers) States(ctx context.Context, d types.NamespacedName) ([]ServerState, error) {
	if d.Name == sourceServers && s.lingering != "" {
		return nil, fmt.Errorf("pod %s: read the metrics: connection refused", s.lingering)
	}
	return s.ReadyStates(ctx, d)
}

func (s *fakeServers) ReadyStates(_ context.Context, d types.NamespacedName) ([]ServerState, error) {
	if d.Name == s.silent && len(s.states[d.Name]) > 0 {
		return nil, errors.New("read the metrics: context deadline exceeded")
	}
	return slices.Clone(s.states[d.Name]), nil
}

func (s *fakeServers) Serving(_ context.Context, d types.NamespacedName) ([]Serving, error) {
	var serving []Serving
	for _, state := range s.states[d.Name] {
		server := Serving{Name: state.Name, Migration: state.Migration, Writes: state.Migration == "" || !state.ReadOnly, Ready: !s.starting[state.Name]}
		if d.Name == s.silent || s.starting[state.Name] {
			server = Serving{Name: state.Name, Ready: server.Ready, Err: errors.New("read the metrics: context deadline exceeded")}
		}
		serving = append(serving, server)
	}
	return serving, nil
}

func (s *fakeServers) Listening(_ context.Context, d types.NamespacedName) ([]string, error) {
	var names []string
	for _, state := range s.states[d.Name] {
		names = append(names, state.Name)
	}
	if d.Name == destinationServers {
		names = append(names, s.stopping...)
	}
	return names, nil
}

// A fixture is a move from three servers to a scaled-down Deployment on the
// other storage, with two Services, Flux and an etcd backup, and the world
// around it, which checks every step keeps the rules of a move.
type fixture struct {
	t         *testing.T
	client    client.Client
	stores    *fakeStores
	servers   *fakeServers
	engines   map[string]string
	selectors map[string]map[string]string
	// r is the cutover running the move, until it stops.
	r          *StorageMigrationReconciler
	done       bool
	stopped    []error
	triggered  bool
	violations []string
	// destinationDown keeps the destination's servers from starting, and
	// startServer changes the last one as it starts.
	destinationDown bool
	// frozen keeps the destination's pods, as frozen processes, until a
	// delete gives them at most a second's grace, before scaling down started
	// their graceful stop.
	frozen, stopping bool
	startServer      func(*ServerState)
	sourceExiting    time.Time
	// denied are the accesses, as accessName names them, that reviews deny.
	denied            []string
	patchErr          error
	beforeStatusWrite func()
	// lose makes a status write land and its response fail, and prune drops
	// the fields the hosting cluster's CRD lacks.
	lose  func(stored, written *infrav1alpha1.StorageMigration) bool
	prune func(*infrav1alpha1.StorageMigrationStatus)
}

func newFixture(t *testing.T) *fixture {
	return newMove(t, infrav1alpha1.StorageTypeEtcd, infrav1alpha1.StorageTypeCockroachDB)
}

func newMove(t *testing.T, from, to infrav1alpha1.StorageType) *fixture {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, infrav1alpha1.AddToScheme(scheme))
	scheme.AddKnownTypeWithName(kustomizationGVK, &unstructured.Unstructured{})
	source, destination := strings.ToLower(string(from)), strings.ToLower(string(to))
	m := &infrav1alpha1.StorageMigration{
		ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name, UID: "first", Generation: 1},
		Spec: infrav1alpha1.StorageMigrationSpec{
			Source:         infrav1alpha1.StorageMigrationEndpoint{Type: from, DeploymentRef: infrav1alpha1.ObjectReference{Name: sourceServers}},
			Destination:    infrav1alpha1.StorageMigrationEndpoint{Type: to, DeploymentRef: infrav1alpha1.ObjectReference{Name: destinationServers}},
			ServiceRefs:    []infrav1alpha1.ObjectReference{{Name: service}, {Name: passthrough}},
			RevisionBuffer: 1000,
			CopyTimeout:    metav1.Duration{Duration: time.Minute},
			StartTimeout:   metav1.Duration{Duration: time.Minute},
			EtcdBackup:     &infrav1alpha1.StorageMigrationBackup{Namespace: "etcd-system", CronJobName: "etcd-backup", MaxAge: metav1.Duration{Duration: time.Hour}},
		},
	}
	src := deployment(sourceServers, 3, source)
	src.Status = appsv1.DeploymentStatus{ObservedGeneration: 1, Replicas: 3, UpdatedReplicas: 3, ReadyReplicas: 3}
	completed := metav1.NewTime(time.Now().Add(-time.Minute))
	objects := []client.Object{
		m, src, deployment(destinationServers, 0, destination), serviceFor(service, "milo-services"), serviceFor(passthrough, ""),
		kustomization("milo-apiserver", false), kustomization("milo-services", true),
		&batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{Namespace: "etcd-system", Name: "manual", OwnerReferences: []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "CronJob", Name: "etcd-backup", UID: "u"}}},
			Status:     batchv1.JobStatus{CompletionTime: &completed, Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}},
		},
	}
	for _, pod := range pods(sourceServers, 3) {
		objects = append(objects, pod)
	}
	f := &fixture{
		t: t, stores: &fakeStores{rev: 500, ids: StorageIDs{storageID(source), storageID(destination)}},
		engines: map[string]string{sourceServers: source, destinationServers: destination}, selectors: map[string]map[string]string{},
	}
	f.stores.called = f.checkCall
	f.servers = &fakeServers{states: map[string][]ServerState{sourceServers: f.newServers(sourceServers, 3)}, held: map[string]int{}}
	f.client = fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithStatusSubresource(m).
		WithInterceptorFuncs(interceptor.Funcs{Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			o := (&client.DeleteOptions{}).ApplyOptions(opts)
			_, pod := obj.(*corev1.Pod)
			if pod && f.frozen && obj.GetLabels()["app.kubernetes.io/instance"] == destinationServers && (f.stopping || ptr.Deref(o.GracePeriodSeconds, 30) > 1) {
				return nil
			}
			if err := c.Delete(ctx, obj, opts...); err != nil || !pod {
				return err
			}
			// A server is gone with its pod.
			for deployment, states := range f.servers.states {
				f.servers.states[deployment] = slices.DeleteFunc(states, func(s ServerState) bool { return s.Name == obj.GetName() })
			}
			return nil
		}, Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			review, ok := obj.(*authorizationv1.SelfSubjectAccessReview)
			if !ok {
				return c.Create(ctx, obj, opts...)
			}
			review.Status.Allowed = !slices.Contains(f.denied, accessName(*review.Spec.ResourceAttributes))
			return nil
		}, SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			written, ok := obj.(*infrav1alpha1.StorageMigration)
			if !ok {
				return c.SubResource(sub).Update(ctx, obj, opts...)
			}
			if before := f.beforeStatusWrite; before != nil {
				f.beforeStatusWrite = nil
				before()
			}
			stored := &infrav1alpha1.StorageMigration{}
			if err := c.Get(ctx, key, stored); err != nil {
				return err
			}
			if f.prune != nil {
				f.prune(&written.Status)
			}
			f.checkStatusWrite(stored, written)
			if err := c.SubResource(sub).Update(ctx, obj, opts...); err != nil {
				return err
			}
			if f.lose != nil && f.lose(stored, written) {
				return errors.New("the response got lost")
			}
			return nil
		}, Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			f.checkPatch(obj)
			if f.patchErr != nil {
				return f.patchErr
			}
			if d, ok := obj.(*appsv1.Deployment); ok && d.Name == destinationServers && ptr.Deref(d.Spec.Replicas, 1) == 0 {
				f.stopping = f.frozen
			}
			return c.Patch(ctx, obj, patch, opts...)
		}}).Build()
	f.restart()
	return f
}

func storageID(engine string) string { return engine + ":1" }

// deployment is a Deployment, applied by Flux, of servers that follow the
// fixture's move, serve from engine and report ready within 2s.
func deployment(name string, replicas int32, engine string) *appsv1.Deployment {
	labels := maps.Clone(serverLabels[name])
	args := []string{"--storage-migration=" + key.String()}
	if engine != "etcd" {
		args = append(args, "--storage-engine="+engine)
	}
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: name, Generation: 1, Labels: map[string]string{fluxNameLabel: "milo-apiserver", fluxNamespaceLabel: "flux-system"}},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To(replicas),
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "milo", Args: args, ReadinessProbe: &corev1.Probe{PeriodSeconds: 2}}}},
			},
		},
	}
}

func serviceFor(name, kustomization string) *corev1.Service {
	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: name}, Spec: corev1.ServiceSpec{Selector: maps.Clone(shared)}}
	if kustomization != "" {
		svc.Labels = map[string]string{fluxNameLabel: kustomization, fluxNamespaceLabel: "flux-system"}
	}
	return svc
}

func kustomization(name string, suspended bool) *unstructured.Unstructured {
	k := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"suspend": suspended}}}
	k.SetGroupVersionKind(kustomizationGVK)
	k.SetNamespace("flux-system")
	k.SetName(name)
	return k
}

func pods(deployment string, n int32) []*corev1.Pod {
	var pods []*corev1.Pod
	for i := range n {
		pods = append(pods, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: fmt.Sprintf("%s-%d", deployment, i), Labels: serverLabels[deployment]}})
	}
	return pods
}

// newServers are n servers of deployment, waiting for a mode.
func (f *fixture) newServers(deployment string, n int) []ServerState {
	states := make([]ServerState, n)
	for i := range states {
		states[i] = ServerState{
			Name: fmt.Sprintf("%s-%d", deployment, i), ReadOnly: true, WritesStopped: true, LeaseWritesStopped: true,
			Version: "v1", EtcdPrefix: "/datum-core", Storage: f.engines[deployment], StorageID: storageID(f.engines[deployment]),
			Migration: key.String(), ShutdownDelay: 10 * time.Second, WatchTerminationGrace: 15 * time.Second, EncryptionConfig: "sha256:aa",
		}
	}
	return states
}

// restart replaces the cutover, as when its Job's pod is replaced.
func (f *fixture) restart() *StorageMigrationReconciler {
	layout, err := NewEtcdLayout("/datum-core")
	require.NoError(f.t, err)
	r := &StorageMigrationReconciler{
		Reader: f.client, Client: f.client, Stores: f.stores, Servers: f.servers, EtcdLayout: layout,
		ServerPoll: time.Second, SourceWatchHold: watchHold, RevisionSample: time.Millisecond, UID: "first",
		Done: func() { f.done = true },
	}
	r.Stop = func(err error) {
		f.stopped = append(f.stopped, err)
		if f.r == r {
			f.r = nil
		}
	}
	f.r, f.done, f.triggered = r, false, true
	return r
}

type check func(*infrav1alpha1.StorageMigration) bool

// A hook acts on the world before a step.
type hook func(*infrav1alpha1.StorageMigration)

func once(when check, act func()) hook {
	acted := false
	return func(m *infrav1alpha1.StorageMigration) {
		if !acted && when(m) {
			acted = true
			act()
		}
	}
}

// at holds once phase is the first not done.
func at(phase infrav1alpha1.StorageMigrationPhase) check {
	return func(m *infrav1alpha1.StorageMigration) bool { next, _ := nextPhase(m); return next == phase }
}

func is(condition string, status metav1.ConditionStatus) check {
	return func(m *infrav1alpha1.StorageMigration) bool {
		c := cond(m, condition)
		return c != nil && c.Status == status
	}
}

// run sets the world up, then moves with act done once when holds.
func (f *fixture) run(setup func(*fixture), when check, act func(*fixture), hooks func(*fixture) []hook) error {
	if setup != nil {
		setup(f)
	}
	var all []hook
	if hooks != nil {
		all = hooks(f)
	}
	if when != nil {
		all = append(all, once(when, func() { act(f) }))
	}
	return f.move(all...)
}

// move runs the move a step at a time: hooks act, the cutover reconciles, and
// the world plays its part. It stops once the move is done, the cutover
// stopped, or nothing would run it again, as at a gate or a failed phase.
func (f *fixture) move(hooks ...hook) error {
	f.t.Helper()
	var err error
	idle := false
	for step := range 2000 {
		for _, h := range hooks {
			h(f.get())
		}
		if idle && !f.triggered {
			return err
		}
		f.triggered = false
		m := f.get()
		var res reconcile.Result
		res, err = f.r.Reconcile(f.t.Context(), request)
		f.play()
		require.Empty(f.t, f.violations, "step %d, at %s", step, phase(m))
		if f.done || f.r == nil {
			return err
		}
		idle = errors.Is(err, reconcile.TerminalError(nil)) || err == nil && res.IsZero()
		switch {
		case err != nil && !idle:
			time.Sleep(f.r.ServerPoll)
		case !idle:
			time.Sleep(res.RequeueAfter)
		}
	}
	f.t.Fatal("the move didn't settle")
	return nil
}

// play moves the world on a step: servers follow their modes, a scaled-down
// source stops listening and its pods exit after their watch grace, the
// destination's servers start and stop with its replicas, and EndpointSlices
// follow the Services.
func (f *fixture) play() {
	f.follow(f.get())
	for name, steps := range f.servers.held {
		switch {
		case steps == 1:
			delete(f.servers.held, name)
		case steps > 1:
			f.servers.held[name]--
		}
	}
	if f.servers.stoppingSteps--; f.servers.stoppingSteps <= 0 {
		f.servers.stopping = nil
	}
	if f.servers.lingeringSteps--; f.servers.lingeringSteps <= 0 {
		f.servers.lingering = ""
	}
	if f.replicas(sourceServers) == 0 {
		if _, listening := f.servers.states[sourceServers]; listening {
			delete(f.servers.states, sourceServers)
			f.sourceExiting = time.Now()
			s := f.deployment(sourceServers)
			s.Status = appsv1.DeploymentStatus{ObservedGeneration: s.Generation}
			require.NoError(f.t, f.client.Status().Update(f.t.Context(), s))
		} else if time.Since(f.sourceExiting) >= 15*time.Second {
			f.stopPods(sourceServers)
		}
	} else if s := f.deployment(sourceServers); len(f.servers.states[sourceServers]) == 0 && s.Status.ReadyReplicas == 0 {
		// A source scaled back up, as a move going back does it, starts again.
		n := ptr.Deref(s.Spec.Replicas, 1)
		s.Status = appsv1.DeploymentStatus{ObservedGeneration: s.Generation, Replicas: n, UpdatedReplicas: n, ReadyReplicas: n}
		require.NoError(f.t, f.client.Status().Update(f.t.Context(), s))
		f.servers.states[sourceServers] = f.newServers(sourceServers, int(n))
		for _, pod := range pods(sourceServers, n) {
			pod.Name += "-again"
			require.NoError(f.t, f.client.Create(f.t.Context(), pod))
		}
	}
	d := f.deployment(destinationServers)
	switch n := ptr.Deref(d.Spec.Replicas, 1); {
	case n == 0 && d.Status.ReadyReplicas > 0:
		for _, s := range f.servers.states[destinationServers] {
			f.servers.stopping = append(f.servers.stopping, s.Name)
		}
		f.servers.stoppingSteps = 3
		delete(f.servers.states, destinationServers)
		f.stopPods(destinationServers)
		d.Status = appsv1.DeploymentStatus{ObservedGeneration: d.Generation}
		require.NoError(f.t, f.client.Status().Update(f.t.Context(), d))
	case n > 0 && len(f.servers.states[destinationServers]) == 0 && !f.destinationDown:
		d.Status = appsv1.DeploymentStatus{ObservedGeneration: d.Generation, Replicas: n, UpdatedReplicas: n, ReadyReplicas: n}
		require.NoError(f.t, f.client.Status().Update(f.t.Context(), d))
		states := f.newServers(destinationServers, int(n))
		for i := range states {
			if f.engines[destinationServers] == "cockroachdb" {
				states[i].RevisionFloor = f.get().Status.RevisionFloor
			}
		}
		if f.startServer != nil {
			f.startServer(&states[n-1])
		}
		f.servers.states[destinationServers] = states
		for _, pod := range pods(destinationServers, n) {
			if err := f.client.Create(f.t.Context(), pod); !apierrors.IsAlreadyExists(err) {
				require.NoError(f.t, err)
			}
		}
	}
	f.route()
	f.checkWorld()
}

// follow has each server take its side's mode. One that took writes of a kind
// the mode now rejects may still have one under way, which its scrape doesn't
// show, until the next step.
func (f *fixture) follow(m *infrav1alpha1.StorageMigration) {
	modes := map[string]infrav1alpha1.StorageMode{sourceServers: m.Status.SourceMode, destinationServers: m.Status.DestinationMode}
	for deployment, servers := range f.servers.states {
		mode := modes[deployment]
		for i := range servers {
			s := &servers[i]
			if _, held := f.servers.held[s.Name]; held || !mode.Valid() {
				continue
			}
			stopped, leasesStopped := s.ReadOnly, !s.LeaseWrites
			s.ReadOnly, s.LeaseWrites, s.ModeChange = mode != infrav1alpha1.StorageModeReadWrite, mode != infrav1alpha1.StorageModeReadOnly, m.Status.ModeChange
			s.WritesStopped, s.LeaseWritesStopped = stopped && s.ReadOnly, leasesStopped && !s.LeaseWrites
		}
	}
}

func (f *fixture) stopPods(deployment string) {
	list := &corev1.PodList{}
	require.NoError(f.t, f.client.List(f.t.Context(), list, client.InNamespace(key.Namespace), client.MatchingLabels(serverLabels[deployment])))
	for i, pod := range list.Items {
		switch {
		case terminated(&pod):
		case i == 0 && deployment == sourceServers:
			pod.Status.Phase, pod.Status.Reason = corev1.PodFailed, "Evicted"
			require.NoError(f.t, f.client.Status().Update(f.t.Context(), &pod))
		default:
			require.NoError(f.t, f.client.Delete(f.t.Context(), &pod))
		}
	}
}

// route lists in each Service's EndpointSlice the running pods it selects, a
// step after its selector changed.
func (f *fixture) route() {
	for _, name := range []string{service, passthrough} {
		svc := &corev1.Service{}
		require.NoError(f.t, f.client.Get(f.t.Context(), types.NamespacedName{Namespace: key.Namespace, Name: name}, svc))
		if !maps.Equal(svc.Spec.Selector, f.selectors[name]) {
			f.selectors[name] = svc.Spec.Selector
			continue
		}
		list := &corev1.PodList{}
		require.NoError(f.t, f.client.List(f.t.Context(), list, client.InNamespace(key.Namespace), client.MatchingLabels(svc.Spec.Selector)))
		slice := &discoveryv1.EndpointSlice{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: name}}
		_, err := controllerutil.CreateOrUpdate(f.t.Context(), f.client, slice, func() error {
			slice.Labels, slice.Endpoints = map[string]string{discoveryv1.LabelServiceName: name}, nil
			for _, pod := range list.Items {
				if !terminated(&pod) {
					slice.Endpoints = append(slice.Endpoints, discoveryv1.Endpoint{
						Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(true)}, TargetRef: &corev1.ObjectReference{Kind: "Pod", Name: pod.Name},
					})
				}
			}
			return nil
		})
		require.NoError(f.t, err)
	}
}

func (f *fixture) violate(format string, args ...any) {
	f.violations = append(f.violations, fmt.Sprintf(format, args...))
}

// checkWorld records a source server taking writes after ReadOnly recorded
// the revision, and both sides taking Lease writes.
func (f *fixture) checkWorld() {
	m := f.get()
	takes := func(deployment string, stopped func(ServerState) bool) bool {
		return !all(f.servers.states[deployment], stopped)
	}
	if m.Status.Revision != 0 && m.Status.SourceMode != infrav1alpha1.StorageModeReadWrite && takes(sourceServers, writesStopped) {
		f.violate("a source server takes writes after ReadOnly recorded the revision")
	}
	if takes(sourceServers, leaseWritesStopped) && takes(destinationServers, leaseWritesStopped) {
		f.violate("both sides take Lease writes")
	}
}

// checkStatusWrite records a write that records the revision, or gives a side
// Lease writes, while a server may still take them, or that stops the
// source's Lease writes before its watches' hold.
func (f *fixture) checkStatusWrite(stored, written *infrav1alpha1.StorageMigration) {
	was, now := stored.Status, written.Status
	answered := func(deployment string, done func(ServerState) bool) bool {
		return all(f.servers.states[deployment], func(s ServerState) bool { return s.ModeChange >= was.ModeChange && done(s) })
	}
	allows := func(mode infrav1alpha1.StorageMode) bool {
		return mode == infrav1alpha1.StorageModeReadWrite || mode == infrav1alpha1.StorageModeReadOnlyExceptLeases
	}
	switch {
	case was.Revision == 0 && now.Revision != 0 && !answered(sourceServers, writesStopped):
		f.violate("ReadOnly recorded the revision while a source server may take writes")
	case !allows(was.DestinationMode) && allows(now.DestinationMode) && !answered(sourceServers, leaseWritesStopped):
		f.violate("the destination got Lease writes while a source server may take them")
	case !allows(was.SourceMode) && allows(now.SourceMode) &&
		!(answered(destinationServers, leaseWritesStopped) || !allows(was.DestinationMode) && all(f.servers.states[destinationServers], leaseWritesStopped)):
		f.violate("the source got Lease writes while a destination server may take them")
	case goingBack(stored) && was.SourceMode != infrav1alpha1.StorageModeReadWrite && now.SourceMode == infrav1alpha1.StorageModeReadWrite &&
		(len(f.servers.states[destinationServers]) > 0 || len(f.servers.stopping) > 0):
		f.violate("going back, the source took writes while a destination server still listened")
	case was.SourceMode != "" && was.SourceMode != infrav1alpha1.StorageModeReadOnly && now.SourceMode == infrav1alpha1.StorageModeReadOnly &&
		time.Since(cond(stored, string(infrav1alpha1.PhaseReadOnly)).LastTransitionTime.Time) < watchHold:
		f.violate("Switch stopped the source's Lease writes before its watches' hold")
	}
}

// checkPatch records a patch the move's phase doesn't make: Start narrows the
// Services and starts the destination, Switch points the Services at it once
// Leases moved, Drain stops the source once the Services route to the
// destination, an abort after Start undoes those, and Preflight suspends Flux.
// Going back starts the source again, points the Services at it only once
// each of its servers takes Lease writes, and stops the destination once the
// Services route to the source.
func (f *fixture) checkPatch(obj client.Object) {
	m := f.get()
	next, _ := nextPhase(m)
	starting := next == infrav1alpha1.PhaseStart && !aborting(m)
	undoing := aborting(m) && cond(m, string(infrav1alpha1.PhaseStart)) != nil
	var ok bool
	switch o := obj.(type) {
	case *appsv1.Deployment:
		n := ptr.Deref(o.Spec.Replicas, 1)
		ok = o.Name == destinationServers && (n > 0 && starting || n == 0 && undoing && (!goingBack(m) || f.routedTo(sourceServers))) ||
			o.Name == sourceServers && n == 0 && next == infrav1alpha1.PhaseDrain && f.routed() ||
			o.Name == sourceServers && n == m.Status.SourceReplicas && undoing && goingBack(m)
	case *corev1.Service:
		switch {
		case maps.Equal(o.Spec.Selector, serverLabels[sourceServers]):
			ok = starting || undoing && (!goingBack(m) || len(f.servers.states[sourceServers]) > 0 &&
				all(f.servers.states[sourceServers], func(s ServerState) bool { return s.ModeChange >= m.Status.ModeChange && s.LeaseWrites }))
		case maps.Equal(o.Spec.Selector, serverLabels[destinationServers]):
			ok = isTrue(m, infrav1alpha1.ConditionLeasesMoved) && isTrue(m, infrav1alpha1.ConditionServicesMoved)
		}
	case *unstructured.Unstructured:
		ok = next == infrav1alpha1.PhasePreflight
	case *infrav1alpha1.StorageMigration:
		ok = slices.Contains(o.Finalizers, infrav1alpha1.FollowedByServersFinalizer) && reflect.DeepEqual(o.Spec, m.Spec)
	}
	if !ok {
		f.violate("%T %s patched at %s", obj, obj.GetName(), next)
	}
}

// checkCall records a call to the stores before the servers allow it.
func (f *fixture) checkCall(call string) {
	m := f.get()
	answered := func(done func(ServerState) bool) bool {
		return all(f.servers.states[sourceServers], func(s ServerState) bool { return s.ModeChange >= m.Status.ModeChange && done(s) })
	}
	switch {
	case call == "presync" && !answered(leaseWrites):
		f.violate("the Leases were presynced before every source server took Lease writes")
	case call == "sync" && !answered(leaseWritesStopped):
		f.violate("the Leases were synced before every source server stopped Lease writes")
	case call == "sync back" && !all(f.servers.states[destinationServers], leaseWritesStopped):
		f.violate("the Leases were synced back before every destination server stopped Lease writes")
	case call == "pass destination" && !all(f.servers.states[destinationServers], leaseWritesStopped):
		f.violate("the source's revision was raised before every destination server stopped Lease writes")
	case call == "sync back" && goingBack(m) && f.stores.rev <= max(f.stores.destinationRev, f.stores.floor):
		f.violate("going back, the Leases were synced back before the source passed the destination's revision")
	case call == "finish" && f.sourcePodsLeft() > 0:
		f.violate("Finish ran with source servers left")
	}
}

// routed reports whether every Service's EndpointSlice lists a destination
// server.
func (f *fixture) routed() bool { return f.routedTo(destinationServers) }

// routedTo reports whether every Service's EndpointSlice lists a server of
// deployment.
func (f *fixture) routedTo(deployment string) bool {
	for _, name := range []string{service, passthrough} {
		slice := &discoveryv1.EndpointSlice{}
		if f.client.Get(f.t.Context(), types.NamespacedName{Namespace: key.Namespace, Name: name}, slice) != nil ||
			!slices.ContainsFunc(slice.Endpoints, func(e discoveryv1.Endpoint) bool { return strings.HasPrefix(e.TargetRef.Name, deployment+"-") }) {
			return false
		}
	}
	return true
}

func (f *fixture) sourcePodsLeft() int {
	list := &corev1.PodList{}
	require.NoError(f.t, f.client.List(f.t.Context(), list, client.InNamespace(key.Namespace), client.MatchingLabels(serverLabels[sourceServers])))
	return len(slices.DeleteFunc(list.Items, func(p corev1.Pod) bool { return terminated(&p) }))
}

func all(states []ServerState, ok func(ServerState) bool) bool {
	return !slices.ContainsFunc(states, func(s ServerState) bool { return !ok(s) })
}

func cond(m *infrav1alpha1.StorageMigration, condition string) *metav1.Condition {
	return meta.FindStatusCondition(m.Status.Conditions, condition)
}

func isTrue(m *infrav1alpha1.StorageMigration, condition string) bool {
	return meta.IsStatusConditionTrue(m.Status.Conditions, condition)
}

func phase(m *infrav1alpha1.StorageMigration) infrav1alpha1.StorageMigrationPhase {
	if next, ok := nextPhase(m); ok {
		return next
	}
	return "Done"
}

func (f *fixture) get() *infrav1alpha1.StorageMigration {
	m := &infrav1alpha1.StorageMigration{}
	require.NoError(f.t, f.client.Get(f.t.Context(), key, m))
	return m
}

// update changes the spec, which runs the cutover again.
func (f *fixture) update(change func(*infrav1alpha1.StorageMigration)) {
	m := f.get()
	change(m)
	m.Generation++
	require.NoError(f.t, f.client.Update(f.t.Context(), m))
	f.triggered = true
}

// remove deletes the StorageMigration, taking its finalizer off first, as
// the runbook's swap for a move back does.
func (f *fixture) remove() {
	m := f.get()
	controllerutil.RemoveFinalizer(m, infrav1alpha1.FollowedByServersFinalizer)
	require.NoError(f.t, f.client.Update(f.t.Context(), m))
	require.NoError(f.t, f.client.Delete(f.t.Context(), m))
}

func (f *fixture) abort() { f.update(func(m *infrav1alpha1.StorageMigration) { m.Spec.Abort = true }) }

func (f *fixture) edit(obj client.Object, change func()) {
	require.NoError(f.t, f.client.Get(f.t.Context(), client.ObjectKeyFromObject(obj), obj))
	change()
	require.NoError(f.t, f.client.Update(f.t.Context(), obj))
}

func (f *fixture) editDeployment(name string, change func(*appsv1.Deployment)) {
	d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: name}}
	f.edit(d, func() { change(d) })
}

func (f *fixture) scale(name string, replicas int32) {
	f.editDeployment(name, func(d *appsv1.Deployment) { d.Spec.Replicas = &replicas })
}

func (f *fixture) point(name string, selector map[string]string) {
	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: name}}
	f.edit(svc, func() { svc.Spec.Selector = selector })
}

func (f *fixture) deployment(name string) *appsv1.Deployment {
	d := &appsv1.Deployment{}
	require.NoError(f.t, f.client.Get(f.t.Context(), types.NamespacedName{Namespace: key.Namespace, Name: name}, d))
	return d
}

func (f *fixture) replicas(name string) int32 { return ptr.Deref(f.deployment(name).Spec.Replicas, 1) }

func (f *fixture) source(i int) *ServerState { return &f.servers.states[sourceServers][i] }

// loseDestination removes n of the destination's servers, as when their pods
// stop being ready.
func (f *fixture) loseDestination(n int) {
	f.servers.states[destinationServers] = f.servers.states[destinationServers][n:]
	d := f.deployment(destinationServers)
	d.Status.ReadyReplicas -= int32(n)
	require.NoError(f.t, f.client.Status().Update(f.t.Context(), d))
}

func (f *fixture) requireSelectors(want map[string]string) {
	f.t.Helper()
	for _, name := range []string{service, passthrough} {
		svc := &corev1.Service{}
		require.NoError(f.t, f.client.Get(f.t.Context(), types.NamespacedName{Namespace: key.Namespace, Name: name}, svc))
		require.Equal(f.t, want, svc.Spec.Selector, name)
	}
}

// requireMoved requires every phase done, with writes on the destination's
// servers alone, the source's gone, and each phase's record.
func (f *fixture) requireMoved() {
	t := f.t
	t.Helper()
	m := f.get()
	require.True(t, f.done)
	for _, p := range append(infrav1alpha1.StorageMigrationPhases, infrav1alpha1.ConditionReady) {
		require.True(t, isTrue(m, string(p)), p)
	}
	require.Equal(t, infrav1alpha1.StorageModeReadOnly, m.Status.SourceMode)
	require.Equal(t, infrav1alpha1.StorageModeReadWrite, m.Status.DestinationMode)
	require.Equal(t, [3]int64{500, 1500, 3}, [3]int64{m.Status.Revision, m.Status.RevisionFloor, int64(m.Status.SourceReplicas)}, "revision, floor, source replicas")
	for _, s := range m.Status.Servers {
		require.False(t, s.Deployment == destinationServers && s.ReadOnly, "AllowWrites waited for %s to take writes", s.Name)
	}
	require.Equal(t, []string{"destination"}, f.stores.syncs)
	require.Equal(t, [3]int{1, 0, 1}, [3]int{f.stores.imports, f.stores.resets, f.stores.finishes}, "imports, resets, finishes")
	require.Equal(t, [2]int32{0, 3}, [2]int32{f.replicas(sourceServers), f.replicas(destinationServers)})
	f.requireSelectors(serverLabels[destinationServers])
	require.Zero(t, f.sourcePodsLeft())
	require.Equal(t, []string{"flux-system/milo-apiserver"}, m.Status.SuspendedKustomizations)
	require.Equal(t, "removed what the move left; resume Flux Kustomizations flux-system/milo-apiserver once Git names the destination's servers",
		cond(m, string(infrav1alpha1.PhaseFinish)).Message)
}

// requireAborted requires the move aborted for reason, saying message, with
// the source's servers writable and, once Start began, the destination's
// stopped and the Services on the source's. A restarted cutover then changes
// nothing.
func (f *fixture) requireAborted(reason, message string) {
	t := f.t
	t.Helper()
	m := f.get()
	c := cond(m, infrav1alpha1.ConditionAborted)
	require.NotNil(t, c)
	require.Equal(t, [2]string{string(metav1.ConditionTrue), reason}, [2]string{string(c.Status), c.Reason}, c.Message)
	require.Contains(t, c.Message, message)
	require.Equal(t, len(m.Status.SuspendedKustomizations) > 0, strings.Contains(c.Message, "resume Flux Kustomizations flux-system/milo-apiserver now"))
	require.Equal(t, infrav1alpha1.StorageModeReadWrite, m.Status.SourceMode)
	require.True(t, all(f.servers.states[sourceServers], readWrite))
	if cond(m, string(infrav1alpha1.PhaseStart)) != nil {
		f.requireSelectors(serverLabels[sourceServers])
		require.Zero(t, f.replicas(destinationServers))
	}
	resets := 0
	if cond(m, string(infrav1alpha1.PhaseCopy)) != nil {
		resets = 1
	}
	require.Equal(t, resets, f.stores.resets)
	require.True(t, f.done)

	f.restart()
	require.NoError(t, f.move())
	require.True(t, f.done)
	require.Equal(t, resets, f.stores.resets)
}

func flow(t *testing.T, name string, test func(*testing.T)) {
	t.Run(name, func(t *testing.T) { synctest.Test(t, test) })
}

// A move runs every phase in either direction, and a cutover restarted once
// it's done finds it done, though the storages changed since Confirm.
func TestReconcileMoves(t *testing.T) {
	gates := []infrav1alpha1.StorageMigrationPhase{infrav1alpha1.PhaseReadOnly, infrav1alpha1.PhaseDrain}
	for name, tc := range map[string]struct {
		from, to infrav1alpha1.StorageType
		run      func(t *testing.T, f *fixture)
	}{
		"to CockroachDB": {},
		"back to etcd":   {from: infrav1alpha1.StorageTypeCockroachDB, to: infrav1alpha1.StorageTypeEtcd},
		"losing the response to each kind of status write once": {run: func(t *testing.T, f *fixture) {
			f.lose = loseEachKindOnce()
			require.NoError(t, f.move(once(at(infrav1alpha1.PhaseReadOnly), func() { f.stores.step = 1 })))
		}},
		"with the source's revision past the floor once its servers stopped, as other writes to etcd push it": {run: func(t *testing.T, f *fixture) {
			f.update(func(m *infrav1alpha1.StorageMigration) {
				m.Spec.Gates = []infrav1alpha1.StorageMigrationPhase{infrav1alpha1.PhaseCheck}
			})
			require.NoError(t, f.move())
			f.stores.rev = 5000
			f.update(func(m *infrav1alpha1.StorageMigration) { m.Spec.Gates = nil })
			require.NoError(t, f.move())
		}},
		"with a source server waiting for a mode": {run: func(t *testing.T, f *fixture) {
			f.servers.starting = map[string]bool{"milo-source-2": true}
			// The server starts once the StorageMigration gives it a mode.
			require.NoError(t, f.move(once(func(m *infrav1alpha1.StorageMigration) bool { return m.Status.SourceMode != "" },
				func() { f.servers.starting = nil })))
		}},
		"through gates": {run: func(t *testing.T, f *fixture) {
			f.update(func(m *infrav1alpha1.StorageMigration) { m.Spec.Gates = gates })
			for _, gate := range gates {
				require.NoError(t, f.move())
				m := f.get()
				require.Equal(t, gate, phase(m))
				require.Nil(t, cond(m, string(gate)), "a gate holds a phase that hasn't started")
				f.update(func(m *infrav1alpha1.StorageMigration) {
					m.Spec.Gates = slices.DeleteFunc(m.Spec.Gates, func(p infrav1alpha1.StorageMigrationPhase) bool { return p == gate })
				})
			}
			require.NoError(t, f.move())
			require.Contains(t, cond(f.get(), string(infrav1alpha1.PhasePreflight)).Message, "the Drain gate keeps the source's servers up past Switch")
		}},
	} {
		flow(t, name, func(t *testing.T) {
			f := newMove(t, cmp.Or(tc.from, infrav1alpha1.StorageTypeEtcd), cmp.Or(tc.to, infrav1alpha1.StorageTypeCockroachDB))
			if tc.run == nil {
				require.NoError(t, f.move())
			} else {
				tc.run(t, f)
			}
			f.requireMoved()

			f.restart()
			f.stores.confirmErr = needsOperator("the destination doesn't record the source its objects came from")
			require.NoError(t, f.move())
			require.True(t, f.done)
			require.Equal(t, 1, f.stores.finishes)
		})
	}
}

// loseEachKindOnce loses the response to the first status write that records
// each condition status, mode, revision, floor or replica count.
func loseEachKindOnce() func(stored, written *infrav1alpha1.StorageMigration) bool {
	lost := map[string]bool{}
	return func(stored, written *infrav1alpha1.StorageMigration) bool {
		was, now := stored.Status, written.Status
		changed := map[string]bool{
			"source=" + string(now.SourceMode):           was.SourceMode != now.SourceMode,
			"destination=" + string(now.DestinationMode): was.DestinationMode != now.DestinationMode,
			"revision": was.Revision != now.Revision, "floor": was.RevisionFloor != now.RevisionFloor, "replicas": was.SourceReplicas != now.SourceReplicas,
		}
		for _, c := range now.Conditions {
			changed[c.Type+"="+string(c.Status)] = !is(c.Type, c.Status)(stored)
		}
		fresh := false
		for kind, ok := range changed {
			if ok && !lost[kind] {
				lost[kind], fresh = true, true
			}
		}
		return fresh
	}
}

// An abort before the Services move, asked for or after a failure or a
// timeout, gives the source its writes back and undoes the move. One asked for
// later is refused until it's removed.
func TestReconcileAborts(t *testing.T) {
	leasesMoved, start := infrav1alpha1.ConditionLeasesMoved, string(infrav1alpha1.PhaseStart)
	for name, tc := range map[string]struct {
		setup func(*fixture)
		// when the move aborts, after act if set.
		when            check
		act             func(*fixture)
		hooks           func(*fixture) []hook
		reason, message string
	}{
		"at ReadOnly, with writes under way": {when: is(string(infrav1alpha1.PhaseReadOnly), metav1.ConditionUnknown)},
		"after Copy":                         {when: at(infrav1alpha1.PhaseStart)},
		"during Start":                       {when: is(start, metav1.ConditionUnknown)},
		"before Switch":                      {when: at(infrav1alpha1.PhaseSwitch)},
		"during the Lease handoff":           {when: is(leasesMoved, metav1.ConditionUnknown)},
		"once Leases moved":                  {when: is(leasesMoved, metav1.ConditionTrue)},
		"once Leases moved, with a Service pointed at the destination during the abort": {when: is(leasesMoved, metav1.ConditionTrue),
			hooks: func(f *fixture) []hook {
				return []hook{once(is(infrav1alpha1.ConditionAborted, metav1.ConditionUnknown), func() { f.point(passthrough, serverLabels[destinationServers]) })}
			}},
		"while Switch commits": {when: is(leasesMoved, metav1.ConditionTrue), act: func(f *fixture) { f.beforeStatusWrite = f.abort }},
		"with a destination server that keeps taking Lease writes": {when: is(leasesMoved, metav1.ConditionTrue), act: func(f *fixture) {
			for _, s := range f.servers.states[destinationServers] {
				f.servers.held[s.Name] = -1
			}
			f.abort()
		}},
		"with the destination's metrics silent and its servers frozen": {when: is(leasesMoved, metav1.ConditionTrue), act: func(f *fixture) {
			f.servers.silent, f.frozen = destinationServers, true
			f.abort()
		}},
		"removed from the spec partway": {when: at(infrav1alpha1.PhaseStart), hooks: func(f *fixture) []hook {
			return []hook{once(is(infrav1alpha1.ConditionAborted, metav1.ConditionUnknown), func() {
				f.update(func(m *infrav1alpha1.StorageMigration) { m.Spec.Abort = false })
			})}
		}},
		"with the storages down for a while": {hooks: func(f *fixture) []hook {
			var down time.Time
			return []hook{
				once(at(infrav1alpha1.PhaseStart), func() {
					down = time.Now()
					f.restart()
					f.stores.identitiesErr = errors.New("connect to cockroachdb: connection refused")
					f.abort()
				}),
				once(func(*infrav1alpha1.StorageMigration) bool { return !down.IsZero() && time.Since(down) >= 5*time.Second }, func() {
					require.Equal(f.t, infrav1alpha1.StorageModeReadWrite, f.get().Status.SourceMode)
					require.Zero(f.t, f.stores.resets)
					f.stores.identitiesErr = nil
				}),
			}
		}},
		"when Copy finds a difference": {setup: func(f *fixture) { f.stores.diffs = []Difference{{Project: "p", Key: "/a", Source: 7}} },
			reason: "CopyFailed", message: `project "p" key "/a": missing from the copy`},
		"when Copy keeps failing": {setup: func(f *fixture) { f.stores.importErr = errors.New("message size 30 MiB bigger than maximum") },
			reason: "CopyTimedOut", message: "The copy didn't finish within 1m0s"},
		"when Copy hangs": {setup: func(f *fixture) { f.stores.hangImport = true }, reason: "CopyTimedOut", message: "The copy didn't finish within 1m0s"},
		"when the destination never starts, gated once Start began": {setup: func(f *fixture) { f.destinationDown = true },
			when: is(start, metav1.ConditionUnknown), act: func(f *fixture) {
				f.update(func(m *infrav1alpha1.StorageMigration) {
					m.Spec.Gates = []infrav1alpha1.StorageMigrationPhase{infrav1alpha1.PhaseStart}
				})
			}, reason: "StartTimedOut", message: "The destination's servers weren't ready within 1m0s"},
		"when the destination's metrics never answer": {setup: func(f *fixture) { f.servers.silent = destinationServers },
			reason: "StartTimedOut", message: "The destination's servers weren't ready within 1m0s"},
		"when a source server's metrics stop answering at ReadOnly": {when: is(string(infrav1alpha1.PhaseReadOnly), metav1.ConditionUnknown),
			act: func(f *fixture) { f.servers.silent = sourceServers }, hooks: func(f *fixture) []hook {
				return []hook{once(is(infrav1alpha1.ConditionAborted, metav1.ConditionUnknown), func() {
					require.Equal(f.t, infrav1alpha1.StorageModeReadWrite, f.get().Status.SourceMode, "the abort gives writes back before it waits on the servers")
					f.servers.silent = ""
				})}
			}, reason: "ReadOnlyTimedOut", message: "The source's servers didn't stop writes within 1m0s"},
		"when destination servers stop before the Lease handoff": {when: at(infrav1alpha1.PhaseSwitch), act: func(f *fixture) { f.loseDestination(2) },
			reason: "SwitchTimedOut", message: "The destination's servers weren't ready for the Lease handoff within 1m0s after the watch hold"},
	} {
		flow(t, name, func(t *testing.T) {
			f := newFixture(t)
			if tc.act == nil {
				tc.act = (*fixture).abort
			}
			require.NoError(t, f.run(tc.setup, tc.when, tc.act, tc.hooks))
			f.requireAborted(cmp.Or(tc.reason, "Done"), tc.message)
		})
	}

	for name, when := range map[string]check{
		"after Switch": at(infrav1alpha1.PhaseDrain),
		"once Switch recorded that Services moved": func(m *infrav1alpha1.StorageMigration) bool {
			return isTrue(m, infrav1alpha1.ConditionServicesMoved) && !isTrue(m, string(infrav1alpha1.PhaseSwitch))
		},
	} {
		flow(t, "refused "+name, func(t *testing.T) {
			f := newFixture(t)
			f.lose = func(stored, written *infrav1alpha1.StorageMigration) bool {
				return !isTrue(stored, infrav1alpha1.ConditionServicesMoved) && isTrue(written, infrav1alpha1.ConditionServicesMoved)
			}
			require.ErrorIs(t, f.move(once(when, f.abort)), reconcile.TerminalError(nil))
			m := f.get()
			refused := cond(m, infrav1alpha1.ConditionAborted)
			require.Equal(t, [2]string{string(metav1.ConditionFalse), reasonTooLate}, [2]string{string(refused.Status), refused.Reason})
			require.Contains(t, refused.Message, "remove spec.abort to finish the move")
			require.Equal(t, infrav1alpha1.StorageModeReadOnly, m.Status.SourceMode)

			f.restart()
			require.NoError(t, f.move())
			require.Equal(t, refused, cond(f.get(), infrav1alpha1.ConditionAborted), "a restarted cutover doesn't refuse again")
			f.update(func(m *infrav1alpha1.StorageMigration) { m.Spec.Abort = false })
			require.NoError(t, f.move())
			f.requireMoved()
		})
	}
}

// Switch hands Lease writes to the destination, or gives them back to the
// source, whatever goes wrong during the handoff, and never lets both sides
// take them. A Switch that fails aborts the move.
func TestReconcileSwitch(t *testing.T) {
	handingOver, moved := is(infrav1alpha1.ConditionLeasesMoved, metav1.ConditionUnknown), is(infrav1alpha1.ConditionLeasesMoved, metav1.ConditionTrue)
	switchStarts := at(infrav1alpha1.PhaseSwitch)
	for name, tc := range map[string]struct {
		setup func(*fixture)
		when  check
		act   func(*fixture)
		hooks func(*fixture) []hook
		// fails is what Switch fails with, presyncs how many handoffs a move
		// that went through started, and superseded whether a stale cutover
		// found another changed the modes and exited.
		fails      string
		presyncs   int
		superseded bool
	}{
		"with the cut gone":                 {setup: func(f *fixture) { f.stores.cutGone = true }, presyncs: 2},
		"with slow checks before the stop":  {setup: func(f *fixture) { f.stores.changesTake = 6 * time.Second }},
		"with two destination servers lost": {when: handingOver, act: func(f *fixture) { f.loseDestination(2) }},
		"with every destination server lost": {when: handingOver, act: func(f *fixture) {
			f.destinationDown = true
			f.loseDestination(3)
		}, hooks: func(f *fixture) []hook {
			return []hook{once(func(m *infrav1alpha1.StorageMigration) bool {
				return f.destinationDown && m.Status.SourceMode == infrav1alpha1.StorageModeReadOnlyExceptLeases
			}, func() { f.destinationDown = false })}
		}, presyncs: 2},
		"with the cutover restarted and the storages down for a while": {hooks: func(f *fixture) []hook {
			var restarted time.Time
			back := func(*infrav1alpha1.StorageMigration) bool {
				return !restarted.IsZero() && time.Since(restarted) >= 3*time.Second
			}
			return []hook{
				once(handingOver, func() {
					restarted = time.Now()
					f.restart()
					f.stores.identitiesErr = errors.New("connection refused")
				}),
				once(back, func() {
					require.Equal(f.t, infrav1alpha1.StorageModeReadOnlyExceptLeases, f.get().Status.SourceMode, "the source got its Lease writes back first")
					f.stores.identitiesErr = nil
				}),
				once(func(*infrav1alpha1.StorageMigration) bool { return len(f.stores.presyncs) == 2 }, func() {
					require.GreaterOrEqual(f.t, f.stores.presyncs[1].Sub(restarted), 3*time.Second+leaseRetryPeriod, "leaders get a retry period to renew")
				}),
			}
		}, presyncs: 2},
		"with the cutover restarted past the deadline": {when: moved, act: func(f *fixture) {
			time.Sleep(10 * time.Second)
			f.restart()
		}},
		"with another cutover's stop during the presync": {setup: func(f *fixture) {
			f.stores.duringPresync = func() { _, _ = f.restart().Reconcile(f.t.Context(), request) }
		}, presyncs: 2, superseded: true},
		"with another cutover's handoff": {hooks: func(f *fixture) []hook {
			var stale *StorageMigrationReconciler
			return []hook{
				once(handingOver, func() { stale = f.r; f.restart() }),
				once(func(*infrav1alpha1.StorageMigration) bool {
					return len(f.stores.presyncs) == 2 && all(f.servers.states[sourceServers], leaseWritesStopped)
				}, func() {
					_, err := stale.Reconcile(f.t.Context(), request)
					require.ErrorContains(f.t, err, "no longer leads")
				}),
			}
		}, presyncs: 2, superseded: true},
		"with another cutover taking over while a sync stalls past the deadline": {setup: func(f *fixture) {
			f.stores.stalledSync = func() { _, _ = f.restart().Reconcile(f.t.Context(), request) }
		}, presyncs: 2, superseded: true},
		"with a stale stop on a retry": {setup: func(f *fixture) { f.stores.cutGone = true }, hooks: func(f *fixture) []hook {
			// A source server reports the first attempt's stop past the give
			// back, and again once the retry stops Lease writes.
			var stale ServerState
			hold := func(steps int) {
				f.servers.states[sourceServers][0], f.servers.held[stale.Name] = stale, steps
			}
			return []hook{
				once(func(*infrav1alpha1.StorageMigration) bool {
					return len(f.stores.presyncs) == 1 && f.source(0).LeaseWritesStopped
				}, func() {
					stale = *f.source(0)
					hold(5)
				}),
				once(func(*infrav1alpha1.StorageMigration) bool { return len(f.stores.presyncs) == 2 }, func() { hold(2) }),
			}
		}, presyncs: 2},
		"past the deadline": {setup: func(f *fixture) { f.stores.stallSync = true }, fails: "the Lease handoff didn't finish within 5s"},
		"past the deadline of the shortest held Lease": {setup: func(f *fixture) {
			// The short Lease's holder renews it during the presync, which the
			// presync's read doesn't show.
			f.stores.stallSync, f.stores.presyncTakes = true, 10*time.Second
			f.stores.duringPresync = func() {
				f.stores.leases = []cockroach.Object{testLease(f.t, "held", 30, time.Now()), testLease(f.t, "short", 9, time.Now()), testLease(f.t, "free", 3, time.Time{})}
			}
		}, fails: "didn't finish within 3s"},
		"with Leases too short to hand over": {setup: func(f *fixture) {
			f.stores.duringPresync = func() { f.stores.leases = []cockroach.Object{testLease(f.t, "short", 3, time.Now())} }
		}, fails: "allow 1s without a renewal"},
		"with a CRD that prunes the deadline": {setup: func(f *fixture) {
			f.prune = func(s *infrav1alpha1.StorageMigrationStatus) { s.LeaseHandoffDeadline = nil }
		}, fails: "lost leaseHandoffDeadline"},
		"with the destination's metrics silent once Leases moved": {when: moved, act: func(f *fixture) { f.servers.silent = destinationServers },
			fails: "didn't take Lease writes by the Lease handoff's deadline"},
		"with the destination's metrics silent and the cutover restarted": {when: moved, act: func(f *fixture) {
			f.servers.silent = destinationServers
			f.restart()
		}, fails: "didn't take Lease writes by the Lease handoff's deadline"},
		"with the floor reached before the stop": {when: switchStarts, act: func(f *fixture) { f.stores.rev = 1500 }, fails: "reached the floor 1500"},
		"with the floor reached after the stop": {when: switchStarts, act: func(f *fixture) { f.stores.rev, f.stores.step = 1400, 200 },
			fails: "reached the floor 1500"},
		"with the floor reached once Leases moved": {when: moved, act: func(f *fixture) { f.stores.rev = 1500 }, fails: "reached the floor 1500"},
		"with too little headroom once Leases moved": {when: moved, act: func(f *fixture) { f.stores.rev = 1100 },
			fails: "is 400 below the floor 1500, less than half of revisionBuffer 1000"},
		"with a write to the source after the freeze": {setup: func(f *fixture) { f.stores.changes = []string{"/projects/p/pods/ns/late"} },
			fails: "1 keys changed in the source since the copy at revision 500, such as /projects/p/pods/ns/late"},
		"with the destination scaled down": {when: switchStarts, act: func(f *fixture) { f.scale(destinationServers, 1) },
			fails: "down to 1 servers, from the 3 Start gave it"},
	} {
		flow(t, name, func(t *testing.T) {
			f := newFixture(t)
			_ = f.run(tc.setup, tc.when, tc.act, tc.hooks)
			if tc.fails != "" {
				f.requireAborted("SwitchFailed", tc.fails)
				return
			}
			f.requireMoved()
			require.Len(t, f.stores.presyncs, cmp.Or(tc.presyncs, 1))
			require.Len(t, f.stopped, map[bool]int{true: 1}[tc.superseded])
			if tc.superseded {
				require.ErrorContains(t, f.stopped[0], "no longer leads")
			}
		})
	}
}

// Preflight, and Start for the destination's servers, refuse a move that
// can't go through before writes stop, and an abort then changes nothing.
// Preflight passes a move it only warns about.
func TestReconcilePreflight(t *testing.T) {
	container := func(change func(*corev1.Container)) func(*fixture) {
		return func(f *fixture) {
			f.editDeployment(destinationServers, func(d *appsv1.Deployment) { change(&d.Spec.Template.Spec.Containers[0]) })
		}
	}
	started := func(change func(*ServerState)) func(*fixture) { return func(f *fixture) { f.startServer = change } }
	// The source's revision moves 10 a second for the 1m Copy timeout, the
	// 1m Start timeout for each of ReadOnly, Start and Switch, the 10s hold,
	// the pods' 30s grace and a minute.
	sampled := func(buffer int64) func(*fixture) {
		return func(f *fixture) {
			f.update(func(m *infrav1alpha1.StorageMigration) { m.Spec.RevisionBuffer = buffer })
			f.r.RevisionSample, f.stores.step = 30*time.Second, 300
		}
	}
	start := string(infrav1alpha1.PhaseStart)
	for name, tc := range map[string]struct {
		setup func(f *fixture)
		// want is what the refusal of condition says, Preflight's unless set,
		// and warns what a Preflight that passes says.
		want, warns, condition string
		noSuspension           bool
	}{
		"another move":           {setup: func(f *fixture) { f.source(1).Migration = "ns/other" }, want: "server milo-source-1 follows storage migration ns/other, not ns/m"},
		"an older source server": {setup: func(f *fixture) { f.source(1).Migration = "" }, want: "doesn't report the storage migration it follows"},
		"another etcd prefix":    {setup: func(f *fixture) { f.source(1).EtcdPrefix = "/registry" }, want: `etcd prefix "/registry"`},
		"no storage reported":    {setup: func(f *fixture) { f.source(1).Storage = "" }, want: "doesn't report the storage it serves from"},
		"mixed versions":         {setup: func(f *fixture) { f.source(1).Version = "v2" }, want: "runs version v2, and the source's v1"},
		"mixed encryption configs": {setup: func(f *fixture) { f.source(1).EncryptionConfig = "sha256:bb" },
			want: "server milo-source-1 has encryption config sha256:bb, and source server milo-source-0 has sha256:aa, so one can't read what the other encrypts"},
		"no encryption config reported": {setup: func(f *fixture) { f.source(1).EncryptionConfig = "" }, want: "doesn't report its encryption config"},
		"encryption configs reloaded automatically": {setup: func(f *fixture) {
			for i := range f.servers.states[sourceServers] {
				f.source(i).EncryptionConfig = storagemode.EncryptionConfigReloads
			}
		}, want: "server milo-source-0 reloads its encryption config automatically"},
		"swapped Deployments": {setup: func(f *fixture) { f.source(1).Storage = "cockroachdb" }, want: "serves from cockroachdb, and this move's source is Etcd"},
		"a long watch grace":  {setup: func(f *fixture) { f.source(1).WatchTerminationGrace = time.Minute }, want: "keeps its watches open for 1m0s"},
		"a short pod grace": {setup: func(f *fixture) {
			f.editDeployment(sourceServers, func(d *appsv1.Deployment) { d.Spec.Template.Spec.TerminationGracePeriodSeconds = ptr.To[int64](20) })
		}, want: "gives its pods 20s to stop"},
		"a destination that doesn't follow the move": {setup: container(func(c *corev1.Container) { c.Args = c.Args[1:] }), want: "doesn't pass --storage-migration=ns/m"},
		"a destination following another move":       {setup: container(func(c *corev1.Container) { c.Args[0] = "--storage-migration=ns/other" }), want: "follow storage migration ns/other"},
		"a destination on etcd":                      {setup: container(func(c *corev1.Container) { c.Args = c.Args[:1] }), want: "serve from etcd, and this move's destination is CockroachDB"},
		"a destination running":                      {setup: func(f *fixture) { f.scale(destinationServers, 1) }, want: "has 1 servers; scale it to 0 first"},
		"a destination still stopping": {setup: func(f *fixture) { require.NoError(f.t, f.client.Create(f.t.Context(), pods(destinationServers, 1)[0])) },
			want: "1 of the destination Deployment milo-destination's servers are still stopping"},
		"a source rolling out": {setup: func(f *fixture) {
			d := f.deployment(sourceServers)
			d.Status.Replicas = 4
			require.NoError(f.t, f.client.Status().Update(f.t.Context(), d))
		}, want: "is rolling out"},
		"a Deployment selecting by expression": {setup: func(f *fixture) {
			f.editDeployment(destinationServers, func(d *appsv1.Deployment) {
				d.Spec.Selector.MatchExpressions = []metav1.LabelSelectorRequirement{{Key: "tier", Operator: metav1.LabelSelectorOpExists}}
			})
		}, want: "must select its pods by matchLabels alone"},
		"a Service routing elsewhere": {setup: func(f *fixture) { f.point(passthrough, map[string]string{"app": "other"}) }, want: "doesn't select the source Deployment"},
		"a missing Service": {setup: func(f *fixture) {
			f.update(func(m *infrav1alpha1.StorageMigration) {
				m.Spec.ServiceRefs = append(m.Spec.ServiceRefs, infrav1alpha1.ObjectReference{Name: "gone"})
			})
		}, want: "Service gone doesn't exist"},
		"an old backup": {setup: func(f *fixture) {
			job := &batchv1.Job{}
			require.NoError(f.t, f.client.Get(f.t.Context(), types.NamespacedName{Namespace: "etcd-system", Name: "manual"}, job))
			job.Status.CompletionTime = ptr.To(metav1.NewTime(time.Now().Add(-2 * time.Hour)))
			require.NoError(f.t, f.client.Status().Update(f.t.Context(), job))
		}, want: "no Job of CronJob etcd-system/etcd-backup completed in the last 1h0m0s"},
		"denied access": {setup: func(f *fixture) { f.denied = []string{"patch services in ns", "list jobs in etcd-system"} },
			want: "the cutover may not patch services in ns, list jobs in etcd-system"},
		"a missing Kustomization": {setup: func(f *fixture) {
			require.NoError(f.t, f.client.Delete(f.t.Context(), kustomization("milo-apiserver", false)))
		},
			want: "Flux Kustomization flux-system/milo-apiserver, which applies what the move changes, isn't in the cluster"},
		"a Flux label without its namespace": {setup: func(f *fixture) {
			svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: passthrough}}
			f.edit(svc, func() { svc.Labels = map[string]string{fluxNameLabel: "milo-services"} })
		}, want: "carries Flux's kustomize.toolkit.fluxcd.io/name label but not its"},
		"a CRD that prunes modeChange": {setup: func(f *fixture) {
			f.prune = func(s *infrav1alpha1.StorageMigrationStatus) { s.ModeChange, s.LeaseHandoffDeadline = 0, nil }
		}, want: "apply this release's StorageMigration CRD, then retry Preflight"},
		"storages the cutover may not change": {setup: func(f *fixture) { f.stores.confirmErr = needsOperator("CockroachDB's objects came from elsewhere") },
			want: "CockroachDB's objects came from elsewhere", condition: infrav1alpha1.ConditionReady},
		"stores that refuse":          {setup: func(f *fixture) { f.stores.preflightErr = needsOperator("CockroachDB isn't empty") }, want: "CockroachDB isn't empty"},
		"a revision buffer too small": {setup: sampled(6799), want: "revisionBuffer is 6799; recreate the move with revisionBuffer at least 6800"},
		"no Copy timeout": {setup: func(f *fixture) {
			f.update(func(m *infrav1alpha1.StorageMigration) { m.Spec.CopyTimeout.Duration = 0 })
		},
			want: "Copy and Start need positive timeouts"},
		"no revision sample": {setup: func(f *fixture) { f.r.RevisionSample = -1 }, want: "the cutover's revision sample is -1ns, and has to be positive"},
		"a destination on another database": {setup: started(func(s *ServerState) { s.StorageID = "cockroachdb:2" }),
			want: "reaches cockroachdb:2, and this move's destination is cockroachdb:1", condition: start},
		"a destination below the floor": {setup: started(func(s *ServerState) { s.RevisionFloor = 1 }), want: "started at revision floor 1, and the copy set 1500", condition: start},
		"a destination with another encryption config": {setup: started(func(s *ServerState) { s.EncryptionConfig = "sha256:bb" }),
			want: "has encryption config sha256:bb, and source server milo-source-0 has sha256:aa", condition: start},
		"a destination without encryption": {setup: started(func(s *ServerState) { s.EncryptionConfig = "none" }),
			want: "has encryption config none, and source server milo-source-0 has sha256:aa", condition: start},
		"a destination that reloads its encryption config": {setup: started(func(s *ServerState) { s.EncryptionConfig = storagemode.EncryptionConfigReloads }),
			want: "reloads its encryption config automatically", condition: start},
		"a source server closing every watch at once": {setup: func(f *fixture) { f.source(1).WatchTerminationGrace = 0 }, warns: "server milo-source-1 closes every watch at once"},
		"a destination slow to report ready": {setup: container(func(c *corev1.Container) { c.ReadinessProbe = &corev1.Probe{InitialDelaySeconds: 10} }),
			warns: "report ready up to 20s after they are"},
		"flags as separate arguments": {setup: container(func(c *corev1.Container) {
			c.Args = []string{"--storage-engine", "cockroachdb", "--storage-migration", "ns/m"}
		})},
		"Flux suspended already": {setup: func(f *fixture) {
			k := kustomization("milo-apiserver", true)
			f.edit(k, func() { k.Object["spec"] = map[string]any{"suspend": true} })
		}, warns: "3 objects", noSuspension: true},
		"a revision buffer that covers the source's writes": {setup: sampled(6800), warns: "the source's revision moves 10.0 a second, 3400 in the 5m40s a move can take"},
	} {
		flow(t, name, func(t *testing.T) {
			f := newFixture(t)
			tc.setup(f)
			if tc.want == "" {
				f.update(func(m *infrav1alpha1.StorageMigration) {
					m.Spec.Gates = []infrav1alpha1.StorageMigrationPhase{infrav1alpha1.PhaseReadOnly}
				})
				require.NoError(t, f.move())
				c := cond(f.get(), string(infrav1alpha1.PhasePreflight))
				require.Equal(t, metav1.ConditionTrue, c.Status, c.Message)
				require.Contains(t, c.Message, tc.warns)
				require.Equal(t, tc.noSuspension, !strings.Contains(c.Message, "suspended Flux"))
				return
			}
			_ = f.move()
			condition := cmp.Or(tc.condition, string(infrav1alpha1.PhasePreflight))
			c := cond(f.get(), condition)
			require.Equal(t, metav1.ConditionFalse, c.Status)
			require.Contains(t, c.Message, tc.want)
			if condition == start {
				f.requireAborted("StartFailed", tc.want)
				return
			}
			require.Equal(t, infrav1alpha1.StorageModeReadWrite, f.get().Status.SourceMode)
			f.abort()
			require.NoError(t, f.move())
			f.requireAborted("Done", "")
		})
	}
}

// The move stops for an operator when something outside it changes what it
// moved, refuses a change, or swaps the storages or the StorageMigration, and
// changes neither storage then.
func TestReconcileStopsOnOutsideChanges(t *testing.T) {
	forbidden := func(resource string) error {
		return apierrors.NewForbidden(schema.GroupResource{Resource: resource}, "x", errors.New("denied by policy"))
	}
	for name, tc := range map[string]struct {
		at     infrav1alpha1.StorageMigrationPhase
		change func(f *fixture)
		// want is what the refusal of condition says, at's unless set.
		want, condition string
		then            func(t *testing.T, f *fixture)
	}{
		"a Service pointed back before Drain": {at: infrav1alpha1.PhaseDrain, change: func(f *fixture) { f.point(passthrough, serverLabels[sourceServers]) },
			want: "something pointed Service milo-passthrough at"},
		"Flux scaling the source back before Check": {at: infrav1alpha1.PhaseCheck, change: func(f *fixture) { f.scale(sourceServers, 3) },
			want: "something scaled the source Deployment milo-source back to 3 servers"},
		"the destination scaled down before AllowWrites": {at: infrav1alpha1.PhaseAllowWrites, change: func(f *fixture) { f.scale(destinationServers, 0) },
			want: "something scaled the destination Deployment milo-destination down to 0 servers"},
		"a Service pointed back before Finish": {at: infrav1alpha1.PhaseFinish, change: func(f *fixture) { f.point(service, shared) },
			want: "something pointed Service milo at"},
		"admission forbidding Drain's scale": {at: infrav1alpha1.PhaseDrain, change: func(f *fixture) { f.patchErr = forbidden("deployments") }, want: "forbidden"},
		"a write to a storage since the copy": {at: infrav1alpha1.PhaseCheck, change: func(f *fixture) {
			f.stores.diffs = []Difference{{Project: "p", Key: "/a", Source: 7}}
		}, want: `project "p" key "/a"`, then: func(t *testing.T, f *fixture) {
			f.stores.diffs = nil
			f.restart()
			require.NoError(t, f.move())
			require.False(t, isTrue(f.get(), string(infrav1alpha1.PhaseCheck)), "a restarted cutover retries a failed phase only once the spec changes")
			f.update(func(*infrav1alpha1.StorageMigration) {})
			require.NoError(t, f.move())
			f.requireMoved()
		}},
		"admission forbidding Start's Service patch": {at: infrav1alpha1.PhaseStart, change: func(f *fixture) { f.patchErr = forbidden("services") },
			want: "forbidden", condition: infrav1alpha1.ConditionAborted, then: func(t *testing.T, f *fixture) {
				require.Equal(t, infrav1alpha1.StorageModeReadWrite, f.get().Status.SourceMode, "the source takes writes, though the abort can't move the Services")
			}},
		"the Deployments made to overlap before Start": {at: infrav1alpha1.PhaseStart, change: func(f *fixture) {
			f.editDeployment(destinationServers, func(d *appsv1.Deployment) {
				d.Spec.Template.Labels, d.Spec.Selector.MatchLabels = maps.Clone(serverLabels[sourceServers]), maps.Clone(serverLabels[sourceServers])
			})
		}, want: "select each other's pods", then: func(t *testing.T, f *fixture) {
			m := f.get()
			require.Contains(t, cond(m, infrav1alpha1.ConditionAborted).Message, "select each other's pods")
			require.Equal(t, infrav1alpha1.StorageModeReadWrite, m.Status.SourceMode)
		}},
		"a Service pointed at the destination by hand": {at: infrav1alpha1.PhaseStart, change: func(f *fixture) {
			f.point(passthrough, serverLabels[destinationServers])
			f.abort()
		}, want: "Switch pointed Services at the destination", condition: infrav1alpha1.ConditionAborted},
		"a cutover restarted with other storages": {at: infrav1alpha1.PhaseStart, change: func(f *fixture) {
			f.restart()
			f.stores.ids.Destination = "cockroachdb:2"
		}, want: "this cutover reaches source etcd:1 and destination cockroachdb:2, and the move started with etcd:1 and cockroachdb:1",
			condition: infrav1alpha1.ConditionReady, then: func(t *testing.T, f *fixture) {
				f.abort()
				_ = f.move()
				m := f.get()
				aborted := cond(m, infrav1alpha1.ConditionAborted)
				require.Equal(t, metav1.ConditionFalse, aborted.Status)
				require.Contains(t, aborted.Message, "the move started with etcd:1 and cockroachdb:1")
				require.Equal(t, infrav1alpha1.StorageModeReadWrite, m.Status.SourceMode)
				require.Zero(t, f.stores.resets)
			}},
		"a replaced StorageMigration": {at: infrav1alpha1.PhaseStart, change: func(f *fixture) {
			m := f.get()
			f.remove()
			replacement := &infrav1alpha1.StorageMigration{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name, UID: "second"}, Spec: m.Spec}
			replacement.Spec.Abort = true
			require.NoError(f.t, f.client.Create(f.t.Context(), replacement))
		}, then: func(t *testing.T, f *fixture) {
			require.Len(t, f.stopped, 1)
			require.ErrorContains(t, f.stopped[0], "UID is second, not first")
			require.Empty(t, f.get().Status.Conditions)
			require.Zero(t, f.stores.resets)

			f.remove()
			_, err := f.restart().Reconcile(t.Context(), request)
			require.NoError(t, err)
			require.ErrorContains(t, f.stopped[1], "not found")
		}},
	} {
		flow(t, name, func(t *testing.T) {
			f := newFixture(t)
			_ = f.move(once(at(tc.at), func() { tc.change(f) }))
			if tc.want != "" {
				c := cond(f.get(), cmp.Or(tc.condition, string(tc.at)))
				require.Equal(t, metav1.ConditionFalse, c.Status)
				require.Contains(t, c.Message, tc.want)
			}
			require.Zero(t, f.stores.finishes)
			if tc.then != nil {
				tc.then(t, f)
			}
		})
	}
}

// A Drain whose source reaches the floor while its servers stop goes back to
// the source rather than hold writes for good, running Switch and Drain the
// other way, with the source's revision raised past every one the destination
// gave out. checkCall, checkPatch and checkStatusWrite hold it to their order.
func TestReconcileGoesBackWhenDrainPassesTheFloor(t *testing.T) {
	for name, tc := range map[string]struct {
		// destinationRev is the destination's highest revision, from Lease
		// writes, when Drain fails.
		destinationRev int64
		// want is the source's revision once the move went back.
		want int64
	}{
		"with the source past the destination": {want: 1501},
		"with the destination ahead":           {destinationRev: 1600, want: 1601},
	} {
		flow(t, name, func(t *testing.T) {
			f := newFixture(t)
			restarted := func(m *infrav1alpha1.StorageMigration) bool {
				return goingBack(m) && len(f.servers.states[sourceServers]) > 0
			}
			movedWhileLingering := false
			require.NoError(t, f.move(once(at(infrav1alpha1.PhaseDrain), func() {
				f.stores.rev, f.stores.destinationRev = 1501, tc.destinationRev
			}), once(restarted, func() {
				// One restarted source server is slow to follow its modes, and
				// one from before Drain is still shutting down.
				f.servers.held[f.source(0).Name] = 4
				f.servers.lingering, f.servers.lingeringSteps = sourceServers+"-old", 40
			}), once(func(m *infrav1alpha1.StorageMigration) bool { return goingBack(m) && f.routedTo(sourceServers) }, func() {
				movedWhileLingering = f.servers.lingering != ""
			})))
			m := f.get()
			drain := cond(m, string(infrav1alpha1.PhaseDrain))
			require.Equal(t, [2]string{string(metav1.ConditionFalse), reasonFloorPassed}, [2]string{string(drain.Status), drain.Reason})
			require.Contains(t, drain.Message, "reached the floor 1500")
			f.requireAborted(reasonFloorPassed, "reached the floor while its servers stopped, so the move went back to the source")
			require.Equal(t, int32(3), f.replicas(sourceServers))
			require.Nil(t, cond(m, string(infrav1alpha1.PhaseAllowWrites)))
			require.Equal(t, tc.want, f.stores.rev)
			require.Positive(t, f.stores.passes)
			require.True(t, movedWhileLingering, "the Services waited for a source server that isn't ready")
		})
	}
}

// Switch times out only after the watch hold it always contains plus
// StartTimeout, and not at all once Leases moved, when an abort could be
// refused with writes held and the handoff's deadline bounds it instead.
func TestTimedOutSwitch(t *testing.T) {
	r := &StorageMigrationReconciler{SourceWatchHold: watchHold}
	for name, tc := range map[string]struct {
		running     time.Duration
		leasesMoved bool
		want        infrav1alpha1.StorageMigrationPhase
	}{
		"within the watch hold and StartTimeout": {running: 65 * time.Second},
		"past them":                              {running: 71 * time.Second, want: infrav1alpha1.PhaseSwitch},
		"past them once Leases moved":            {running: 5 * time.Minute, leasesMoved: true},
	} {
		t.Run(name, func(t *testing.T) {
			m := &infrav1alpha1.StorageMigration{}
			m.Spec.StartTimeout.Duration = time.Minute
			meta.SetStatusCondition(&m.Status.Conditions, metav1.Condition{Type: string(infrav1alpha1.PhaseSwitch), Status: metav1.ConditionUnknown, Reason: "Running"})
			cond(m, string(infrav1alpha1.PhaseSwitch)).LastTransitionTime = metav1.NewTime(time.Now().Add(-tc.running))
			if tc.leasesMoved {
				meta.SetStatusCondition(&m.Status.Conditions, metav1.Condition{Type: infrav1alpha1.ConditionLeasesMoved, Status: metav1.ConditionTrue, Reason: "Synced"})
			}
			require.Equal(t, tc.want, r.timedOut(m))
		})
	}
}

// Retries after errors back off no further than maxRetryBackoff, however many
// fail in a row.
func TestRetryBackoffIsCapped(t *testing.T) {
	limiter := retryLimiter()
	var wait time.Duration
	for range 30 {
		wait = limiter.When(request)
	}
	require.Equal(t, maxRetryBackoff, wait)
}

// takingWrites lists, per side, which servers take writes.
func (f *fixture) takingWrites() map[string][]bool {
	w := map[string][]bool{}
	for _, d := range []string{sourceServers, destinationServers} {
		for _, s := range f.servers.states[d] {
			w[d] = append(w[d], s.Migration == "" || !s.ReadOnly)
		}
	}
	return w
}

// recreate replaces the StorageMigration with one of the same spec and no
// status, and a cutover that runs it.
func (f *fixture) recreate() {
	m := f.get()
	f.remove()
	require.NoError(f.t, f.client.Create(f.t.Context(), &infrav1alpha1.StorageMigration{
		ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name, UID: "second"}, Spec: m.Spec}))
	f.restart().UID = "second"
}

// strayDestination adds a ready destination server that follows no move, to
// a source whose servers take writes.
func (f *fixture) strayDestination() {
	for i := range f.servers.states[sourceServers] {
		f.source(i).ReadOnly = false
	}
	f.servers.states[destinationServers] = f.newServers(destinationServers, 1)
	f.servers.states[destinationServers][0].Migration = ""
}

func TestReconcileRefusesAMoveThatFinished(t *testing.T) {
	live := [2]infrav1alpha1.StorageMode{infrav1alpha1.StorageModeReadOnly, infrav1alpha1.StorageModeReadWrite}
	for name, tc := range map[string]struct {
		setup  func(f *fixture)
		reason string
		want   string
		// modes are the source's and destination's modes the refusal leaves.
		modes [2]infrav1alpha1.StorageMode
	}{
		"recreated after it finished": {setup: func(f *fixture) {
			require.NoError(f.t, f.move())
			f.requireMoved()
			f.recreate()
		}, reason: reasonAlreadyMoved, want: "destination server milo-destination-0 already takes writes", modes: live},
		"recreated after it finished and its source came back waiting for a mode": {setup: func(f *fixture) {
			require.NoError(f.t, f.move())
			f.recreate()
			f.scale(sourceServers, 3)
			f.servers.states[sourceServers] = f.newServers(sourceServers, 3)
			f.servers.starting = map[string]bool{"milo-source-0": true, "milo-source-1": true, "milo-source-2": true}
		}, reason: reasonAlreadyMoved, want: "destination server milo-destination-0 already takes writes", modes: live},
		"recreated after it finished, with a destination server waiting for a mode": {setup: func(f *fixture) {
			require.NoError(f.t, f.move())
			f.recreate()
			f.servers.starting = map[string]bool{"milo-destination-0": true}
		}, reason: reasonAlreadyMoved, want: "destination server milo-destination-1 already takes writes", modes: live},
		"recreated after it finished, with the response to its modes lost": {setup: func(f *fixture) {
			require.NoError(f.t, f.move())
			f.recreate()
			f.lose = loseEachKindOnce()
		}, reason: reasonAlreadyMoved, want: "destination server milo-destination-0 already takes writes", modes: live},
		"recreated after it finished, with every destination server waiting for a mode": {setup: func(f *fixture) {
			require.NoError(f.t, f.move())
			f.recreate()
			f.scale(sourceServers, 3)
			f.servers.states[sourceServers] = f.newServers(sourceServers, 3)
			f.servers.starting = map[string]bool{"milo-destination-0": true, "milo-destination-1": true, "milo-destination-2": true}
		}, reason: reasonRefused, want: "the Services point at the destination's servers"},
		"with a destination server that follows no move": {setup: (*fixture).strayDestination,
			reason: reasonRefused, want: "destination server milo-destination-0 takes writes but doesn't follow this move"},
		"with a destination server that follows no move while the source waits for a mode": {setup: func(f *fixture) {
			f.strayDestination()
			f.servers.starting = map[string]bool{"milo-source-0": true, "milo-source-1": true, "milo-source-2": true}
		}, reason: reasonRefused, want: "destination server milo-destination-0 takes writes but doesn't follow this move"},
		"with both sides taking writes": {setup: func(f *fixture) {
			f.strayDestination()
			f.servers.states[destinationServers][0].Migration = key.String()
			f.servers.states[destinationServers][0].ReadOnly = false
		}, reason: reasonRefused, want: "destination server milo-destination-0 and source server milo-source-0 both take writes"},
		"with no server on either side": {setup: func(f *fixture) {
			f.scale(sourceServers, 0)
			delete(f.servers.states, sourceServers)
		}, reason: reasonRefused, want: "no server of the source Deployment milo-source is ready"},
	} {
		flow(t, name, func(t *testing.T) {
			f := newFixture(t)
			tc.setup(f)
			before := f.takingWrites()
			_ = f.move()
			m := f.get()
			ready := cond(m, infrav1alpha1.ConditionReady)
			require.NotNil(t, ready)
			require.Equal(t, metav1.ConditionFalse, ready.Status)
			require.Equal(t, tc.reason, ready.Reason)
			require.Contains(t, ready.Message, tc.want)
			require.Equal(t, tc.modes, [2]infrav1alpha1.StorageMode{m.Status.SourceMode, m.Status.DestinationMode},
				"servers that start read the modes the servers run")
			require.Equal(t, before, f.takingWrites(), "each server takes writes as before")

			f.restart().UID = m.UID
			_ = f.move()
			require.Equal(t, before, f.takingWrites(), "a restarted cutover leaves each server's writes alone")
			if tc.reason == reasonAlreadyMoved {
				require.Equal(t, m.Status, f.get().Status, "a restarted cutover leaves the finished move alone")
			}
		})
	}
}

// A refused move that the operator fixes as its message says starts when the
// cutover runs again.
func TestReconcileStartsARefusedMoveOnceFixed(t *testing.T) {
	for name, tc := range map[string]struct {
		setup, fix func(f *fixture)
	}{
		"with a destination server that follows no move": {setup: (*fixture).strayDestination, fix: func(f *fixture) {
			delete(f.servers.states, destinationServers)
		}},
		"with the source scaled to 0": {setup: func(f *fixture) {
			f.scale(sourceServers, 0)
			delete(f.servers.states, sourceServers)
		}, fix: func(f *fixture) {
			f.scale(sourceServers, 3)
			f.servers.states[sourceServers] = f.newServers(sourceServers, 3)
		}},
	} {
		flow(t, name, func(t *testing.T) {
			f := newFixture(t)
			tc.setup(f)
			_ = f.move()
			require.Equal(t, reasonRefused, cond(f.get(), infrav1alpha1.ConditionReady).Reason)
			tc.fix(f)
			f.restart().UID = f.get().UID
			require.NoError(t, f.move())
			f.requireMoved()
		})
	}
}

// ReadOnly waits for a source server that is shutting down, which may still
// finish a write it took, before Copy records the revision.
func TestReconcileReadOnlyWaitsForSourceServersShuttingDown(t *testing.T) {
	flow(t, "a source server shutting down during ReadOnly", func(t *testing.T) {
		f := newFixture(t)
		recordedWhileLingering := false
		require.NoError(t, f.move(once(at(infrav1alpha1.PhaseReadOnly), func() {
			f.servers.lingering, f.servers.lingeringSteps = sourceServers+"-old", 10
		}), once(func(m *infrav1alpha1.StorageMigration) bool { return m.Status.Revision != 0 }, func() {
			recordedWhileLingering = f.servers.lingering != ""
		})))
		f.requireMoved()
		require.False(t, recordedWhileLingering, "Copy recorded the revision while a source server shut down")
	})
}

// Source servers that wait for their first mode get it, so the move starts.
func TestReconcileGivesWaitingSourceServersTheirFirstMode(t *testing.T) {
	flow(t, "source servers waiting for a mode", func(t *testing.T) {
		f := newFixture(t)
		f.servers.starting = map[string]bool{"milo-source-0": true, "milo-source-1": true, "milo-source-2": true}
		require.NoError(t, f.move(once(func(m *infrav1alpha1.StorageMigration) bool { return m.Status.SourceMode != "" }, func() {
			f.servers.starting = nil
		})))
		f.requireMoved()
	})
}

func TestStorageMigrationStaysWhileServersFollowIt(t *testing.T) {
	flow(t, "deleted after the move", func(t *testing.T) {
		f := newFixture(t)
		require.NoError(t, f.move())
		f.requireMoved()
		require.Contains(t, f.get().Finalizers, infrav1alpha1.FollowedByServersFinalizer)

		require.NoError(t, f.client.Delete(t.Context(), f.get()))
		require.NotNil(t, f.get().DeletionTimestamp, "the finalizer keeps a deleted StorageMigration")
		_, err := f.restart().Reconcile(t.Context(), request)
		require.NoError(t, err)
		require.Len(t, f.stopped, 1)
		require.ErrorContains(t, f.stopped[0], "is being deleted")
	})
}

func TestRetire(t *testing.T) {
	for name, tc := range map[string]struct {
		setup func(f *fixture)
		// want is the error, or "" when the StorageMigration is deleted.
		want string
	}{
		"while destination servers follow the move": {want: "StorageMigration ns/m stays, since servers milo-destination-0, milo-destination-1, milo-destination-2 still follow it"},
		"once its servers follow none": {setup: func(f *fixture) {
			for i := range f.servers.states[destinationServers] {
				f.servers.states[destinationServers][i].Migration = ""
			}
		}},
		"while a server's metrics don't answer": {setup: func(f *fixture) { f.servers.silent = destinationServers },
			want: "couldn't read server milo-destination-0 of Deployment milo-destination, so StorageMigration ns/m stays"},
	} {
		flow(t, name, func(t *testing.T) {
			f := newFixture(t)
			require.NoError(t, f.move())
			f.requireMoved()
			if tc.setup != nil {
				tc.setup(f)
			}
			_, err := Retire(t.Context(), f.client, f.servers, key)
			if tc.want != "" {
				require.ErrorContains(t, err, tc.want)
				require.Contains(t, f.get().Finalizers, infrav1alpha1.FollowedByServersFinalizer, "the StorageMigration stays")
				return
			}
			require.NoError(t, err)
			require.True(t, apierrors.IsNotFound(f.client.Get(t.Context(), key, &infrav1alpha1.StorageMigration{})))
			done, err := Retire(t.Context(), f.client, f.servers, key)
			require.NoError(t, err)
			require.Contains(t, done, "already gone")
		})
	}
}
