package migration

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infrav1alpha1 "go.miloapis.com/milo/pkg/apis/infrastructure/v1alpha1"
)

// A ServerState is what one API server reports about its storage.
type ServerState struct {
	Name string
	// ReadOnly and WritesInFlight are about writes other than to Leases.
	ReadOnly       bool
	WritesInFlight int64
	// LeaseWrites is whether the server's storage accepts writes to Leases.
	LeaseWrites         bool
	LeaseWritesInFlight int64
	// WritesStopped and LeaseWritesStopped are whether no write, other than
	// to a Lease or to one, can reach the server's storage. Each comes from
	// one value the server reads in order, which ReadOnly and WritesInFlight,
	// scraped separately, can't show.
	WritesStopped      bool
	LeaseWritesStopped bool
	// Version and EtcdPrefix identify the server's binary and where in etcd
	// it keeps shared resources.
	Version, EtcdPrefix string
	// Storage is the engine the server serves from, as its --storage-engine
	// flag names it.
	Storage string
	// Migration is the StorageMigration the server follows, as
	// <namespace>/<name>.
	Migration string
	// ShutdownDelay is how long the server keeps listening once it shuts
	// down, and WatchTerminationGrace how long it then gives its watches to
	// close.
	ShutdownDelay, WatchTerminationGrace time.Duration
	// StorageID is the storage the server reaches, as EtcdIdentity or
	// cockroach.DatabaseIdentity name it, and RevisionFloor the floor a
	// CockroachDB-backed server read when it started.
	StorageID     string
	RevisionFloor int64
}

// Servers reports the API servers of a Deployment.
type Servers interface {
	States(ctx context.Context, deployment types.NamespacedName) ([]ServerState, error)
	// Listening names the Deployment's servers that may still take a new
	// request: each but one that is shutting down and has closed its port.
	Listening(ctx context.Context, deployment types.NamespacedName) ([]string, error)
}

// Stores are the storages a move copies between.
type Stores interface {
	// SourceRevision returns the source's current revision.
	SourceRevision(ctx context.Context) (int64, error)
	// ImportedFloor returns the floor an import set in the destination, and
	// whether one did.
	ImportedFloor(ctx context.Context) (int64, bool, error)
	// Import copies the source's objects at rev, where every write but a
	// Lease's stopped for good, into the destination, and sets floor.
	Import(ctx context.Context, rev, floor int64, ids StorageIDs) error
	// Compare returns how many objects the source holds at rev and each one
	// the destination doesn't hold alike.
	Compare(ctx context.Context, rev int64) (int, []Difference, error)
	// Preflight checks both storages can take the move, and says what it
	// found, such as how long reading the source takes.
	Preflight(ctx context.Context) (string, error)
	// Reset removes the destination's copy, so a move can start over.
	Reset(ctx context.Context, ids StorageIDs) error
	// Identities name the storages the cutover reaches, as servers name the
	// ones they reach.
	Identities(ctx context.Context) (StorageIDs, error)
	// Bind returns the stores, reaching only the storages ids name from then
	// on, and recording what they copy as by's, which their Reset alone
	// removes.
	Bind(ids StorageIDs, by string) Stores
	// Confirm checks, before the move first records ids, that it may change
	// the storages they name. A cutover that restarts later only checks it
	// reaches the same ones, since the move may have changed what Confirm
	// checks.
	Confirm(ctx context.Context, ids StorageIDs) error
	// SourceChanges returns the source's keys, Leases aside, that changed
	// since the copy, by a write its servers no longer counted as under way.
	SourceChanges(ctx context.Context) ([]string, error)
	// SyncLeasesToDestination makes the destination hold exactly the
	// source's Leases, and SyncLeasesToSource the other way. Each runs while
	// neither side takes Lease writes.
	SyncLeasesToDestination(ctx context.Context) error
	SyncLeasesToSource(ctx context.Context) error
	// Finish removes what the move left behind that would stop the next one,
	// once no source server is left, and says what it removed.
	Finish(ctx context.Context, ids StorageIDs) (string, error)
}

// StorageIDs name the storages of a move, as servers name the ones they
// reach. Import, Reset and Finish check each storage they change against
// them, on the connections they change it through.
type StorageIDs struct{ Source, Destination string }

// A StorageMigrationReconciler runs the phases of a StorageMigration, one per
// reconcile, and records each in the resource's status, so a reconciler that
// stops carries on where it left off. A phase that fails in a way only an
// operator can fix is marked failed and runs again only once the spec
// changes, such as when its gate is added and removed. One that fails while
// writes are held, before a Service points at the destination, aborts the
// move instead.
type StorageMigrationReconciler struct {
	// Reader reads without a cache, so a phase never acts on status older
	// than the reconciler's last write, and the reconciler caches nothing but
	// the StorageMigration.
	Reader client.Reader
	// Client writes the StorageMigration's status, the Deployments and the
	// Service.
	Client  client.Client
	Stores  Stores
	Servers Servers
	// EtcdLayout is where the API servers keep objects in etcd, which every
	// server on both sides has to agree on.
	EtcdLayout EtcdLayout
	// ServerPoll is how soon the reconciler looks at the servers again while
	// they aren't where a phase needs them.
	ServerPoll time.Duration
	// SourceWatchHold is how long after writes stop Switch starts, and Drain
	// after it. A watcher learns the source's last revision only from its
	// next bookmark, which an etcd-backed server sends about once a minute,
	// and one whose watch closes first resumes too far back for CockroachDB
	// and lists again.
	SourceWatchHold time.Duration
	// RevisionSample is how long Preflight watches the source's revision to
	// learn how fast it moves.
	RevisionSample time.Duration
	// Done is called once every phase is done.
	Done func()
	// UID is the StorageMigration's as the cutover first read it, so it acts
	// on no other made under the same name. Stop ends the cutover with an
	// error once that one is gone.
	UID  types.UID
	Stop func(error)

	// storages are what Stores.Identities returned, once read.
	storages *StorageIDs
}

// next runs the reconciler again right away, as it has to once a phase is
// done: its own status writes don't, since only spec changes trigger it.
var next = reconcile.Result{RequeueAfter: time.Millisecond}

// SetupWithManager runs the reconciler for the StorageMigrations mgr caches.
func (r *StorageMigrationReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		// The reconciler's own status writes would otherwise requeue it at once,
		// and the server poll would never wait. It requeues itself instead.
		For(&infrav1alpha1.StorageMigration{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		WithOptions(controller.Options{MaxConcurrentReconciles: 1}).
		Complete(r)
}

func (r *StorageMigrationReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	m, err := r.get(ctx, req.NamespacedName)
	if ctx.Err() != nil {
		// Once the move is done, the manager stops, and reconciles still
		// queued end here.
		return reconcile.Result{}, nil
	}
	if apierrors.IsNotFound(err) || errors.Is(err, errReplaced) {
		if r.Stop != nil {
			r.Stop(fmt.Errorf("StorageMigration %s is gone: %w", req.NamespacedName, err))
		}
		return reconcile.Result{}, nil
	}
	if err != nil {
		return reconcile.Result{}, err
	}
	if m.Status.SourceMode == "" || m.Status.DestinationMode == "" {
		// Servers on each side wait for a mode before they serve. Until the
		// ReadOnly phase, the source stays read-write and the destination
		// read-only.
		klog.InfoS("Setting the starting storage modes", "storageMigration", req.NamespacedName)
		return next, r.updateStatus(ctx, req.NamespacedName, func(m *infrav1alpha1.StorageMigration) {
			if m.Status.SourceMode == "" {
				m.Status.SourceMode = infrav1alpha1.StorageModeReadWrite
			}
			if m.Status.DestinationMode == "" {
				m.Status.DestinationMode = infrav1alpha1.StorageModeReadOnly
			}
		})
	}
	// An abort gives the source its writes back before it reaches either
	// storage, so a destination that is down doesn't keep the source frozen.
	if m.Spec.Abort || timedOut(m) != "" || aborting(m) {
		return r.abort(ctx, m)
	}
	if failedWhileHeld(m) != "" {
		// Writes stay held until an operator acts, so the move aborts while
		// that costs nothing, before a Service points at the destination.
		moved, err := r.servicesMoved(ctx, m)
		if err != nil {
			return reconcile.Result{}, err
		}
		if !moved {
			return r.abort(ctx, m)
		}
	}
	// Every step after this one changes the storages, so a cutover that
	// reaches others than the move started with stops before any.
	if err := r.checkStorages(ctx, m); err != nil {
		if !errors.Is(err, errNeedsOperator) {
			return reconcile.Result{}, err
		}
		klog.ErrorS(err, "The storage migration needs an operator", "storageMigration", req.NamespacedName)
		return reconcile.Result{}, errors.Join(reconcile.TerminalError(err),
			r.setCondition(ctx, req.NamespacedName, infrav1alpha1.ConditionReady, metav1.ConditionFalse, "WrongStorage", err.Error()))
	}
	phase, ok := nextPhase(m)
	if !ok {
		if !meta.IsStatusConditionTrue(m.Status.Conditions, infrav1alpha1.ConditionReady) {
			if err := r.setCondition(ctx, req.NamespacedName, infrav1alpha1.ConditionReady, metav1.ConditionTrue, "Done", "Every phase is done"); err != nil {
				return reconcile.Result{}, err
			}
		}
		klog.InfoS("The storage migration is done", "storageMigration", req.NamespacedName)
		r.Done()
		return reconcile.Result{}, nil
	}
	// A gate holds a phase that hasn't started, so it can't stop one partway,
	// along with the timeout that would abort it.
	if c := meta.FindStatusCondition(m.Status.Conditions, string(phase)); slices.Contains(m.Spec.Gates, phase) && (c == nil || c.Status != metav1.ConditionUnknown) {
		klog.InfoS("Waiting for the gate to be removed", "storageMigration", req.NamespacedName, "phase", phase)
		return reconcile.Result{}, nil
	}
	if c := meta.FindStatusCondition(m.Status.Conditions, string(phase)); c != nil && c.Status == metav1.ConditionFalse && c.ObservedGeneration == m.Generation {
		klog.InfoS("Waiting for an operator to retry the failed phase", "storageMigration", req.NamespacedName, "phase", phase, "reason", c.Message)
		return reconcile.Result{}, nil
	}

	out, err := r.run(ctx, m, phase)
	switch {
	case (errors.Is(err, errNeedsOperator) || apierrors.IsForbidden(err)) && holdsWrites(phase):
		// The next reconcile aborts, as nothing else would trigger it.
		_, ferr := r.fail(ctx, req.NamespacedName, string(phase), err)
		if !errors.Is(ferr, reconcile.TerminalError(nil)) {
			return reconcile.Result{}, ferr
		}
		return next, nil
	case errors.Is(err, errNeedsOperator) || apierrors.IsForbidden(err):
		return r.fail(ctx, req.NamespacedName, string(phase), err)
	case err != nil:
		return reconcile.Result{}, err
	case out.wait > 0:
		return reconcile.Result{RequeueAfter: out.wait}, nil
	}
	klog.InfoS("Finished a phase of the storage migration", "storageMigration", req.NamespacedName, "phase", phase, "message", out.message)
	return next, r.setCondition(ctx, req.NamespacedName, string(phase), metav1.ConditionTrue, "Done", out.message)
}

// fail marks condition failed for an operator, and stops retrying.
func (r *StorageMigrationReconciler) fail(ctx context.Context, key types.NamespacedName, condition string, err error) (reconcile.Result, error) {
	klog.ErrorS(err, "The storage migration needs an operator", "storageMigration", key, "condition", condition)
	if serr := r.setCondition(ctx, key, condition, metav1.ConditionFalse, "Failed", err.Error()); serr != nil {
		return reconcile.Result{}, serr
	}
	return reconcile.Result{}, reconcile.TerminalError(err)
}

// abort undoes a move that hasn't reached Switch: the source's servers go
// back to read-write, the destination's stop, and the destination's copy is
// removed. Once Switch is done, clients have seen the destination's
// revisions, and going back is a move the other way.
func (r *StorageMigrationReconciler) abort(ctx context.Context, m *infrav1alpha1.StorageMigration) (reconcile.Result, error) {
	key := client.ObjectKeyFromObject(m)
	aborted := meta.FindStatusCondition(m.Status.Conditions, infrav1alpha1.ConditionAborted)
	moved, err := r.servicesMoved(ctx, m)
	if err != nil {
		return reconcile.Result{}, err
	}
	switch {
	case aborted != nil && aborted.Status == metav1.ConditionTrue:
		r.Done()
		return reconcile.Result{}, nil
	case aborted != nil && aborted.Status == metav1.ConditionFalse && aborted.ObservedGeneration == m.Generation:
		return reconcile.Result{}, nil
	case meta.IsStatusConditionTrue(m.Status.Conditions, string(infrav1alpha1.PhaseSwitch)) || (moved && (aborted == nil || aborted.Reason == reasonTooLate)):
		err := needsOperator("Switch pointed Services at the destination, so clients have seen its revisions; remove spec.abort to finish the move, " +
			"then go back with a StorageMigration the other way")
		klog.ErrorS(err, "Refusing to abort the storage migration", "storageMigration", key)
		return reconcile.Result{}, errors.Join(reconcile.TerminalError(err), r.setCondition(ctx, key, infrav1alpha1.ConditionAborted,
			metav1.ConditionFalse, reasonTooLate, err.Error()))
	case aborted == nil || aborted.Reason == reasonTooLate:
		// The abort is recorded before it changes anything, so the move stays
		// aborted even if spec.abort is removed partway.
		if err := r.setCondition(ctx, key, infrav1alpha1.ConditionAborted, metav1.ConditionUnknown, "Aborting", "Undoing the move"); err != nil {
			return reconcile.Result{}, err
		}
	}
	wait, err := r.undo(ctx, m)
	switch {
	case errors.Is(err, errNeedsOperator) || apierrors.IsForbidden(err):
		return r.fail(ctx, key, infrav1alpha1.ConditionAborted, err)
	case err != nil || wait > 0:
		return reconcile.Result{RequeueAfter: wait}, err
	}
	reason, message := "Done", "The source's servers are read-write, and the destination's copy is removed"+resumeFlux(m, "now")
	if !m.Spec.Abort {
		switch timedOut(m) {
		case infrav1alpha1.PhaseCopy:
			reason, message = "CopyTimedOut", fmt.Sprintf("The copy didn't finish within %s. %s", m.Spec.CopyTimeout.Duration, message)
		case infrav1alpha1.PhaseStart:
			reason, message = "StartTimedOut", fmt.Sprintf("The destination's servers weren't ready within %s. %s", m.Spec.StartTimeout.Duration, message)
		case "":
			if p := failedWhileHeld(m); p != "" {
				c := meta.FindStatusCondition(m.Status.Conditions, string(p))
				reason, message = string(p)+"Failed", fmt.Sprintf("%s failed: %s. %s", p, c.Message, message)
			}
		}
	}
	klog.InfoS("Aborted the storage migration", "storageMigration", key, "reason", reason)
	if err := r.setCondition(ctx, key, infrav1alpha1.ConditionAborted, metav1.ConditionTrue, reason, message); err != nil {
		return reconcile.Result{}, err
	}
	r.Done()
	return reconcile.Result{}, nil
}

// checkStorages records the storages the cutover reaches the first time it
// runs the move, and fails if it reaches others later, such as after the Job
// restarted with other flags.
func (r *StorageMigrationReconciler) checkStorages(ctx context.Context, m *infrav1alpha1.StorageMigration) error {
	if r.storages == nil {
		ids, err := r.Stores.Identities(ctx)
		if err != nil {
			return err
		}
		r.storages = &ids
		r.Stores = r.Stores.Bind(ids, string(m.UID))
	}
	if m.Status.SourceStorage == "" {
		if err := r.Stores.Confirm(ctx, *r.storages); err != nil {
			return err
		}
		return r.updateStatus(ctx, client.ObjectKeyFromObject(m), func(m *infrav1alpha1.StorageMigration) {
			m.Status.SourceStorage, m.Status.DestinationStorage = r.storages.Source, r.storages.Destination
		})
	}
	if m.Status.SourceStorage != r.storages.Source || m.Status.DestinationStorage != r.storages.Destination {
		return needsOperator("this cutover reaches source %s and destination %s, and the move started with %s and %s; run it with the storage flags the move started with",
			r.storages.Source, r.storages.Destination, m.Status.SourceStorage, m.Status.DestinationStorage)
	}
	return nil
}

// reasonTooLate is the Aborted reason of an abort refused because Switch is
// done. The move then carries on once spec.abort is removed.
const reasonTooLate = "TooLate"

// servicesMoved reports whether Switch pointed a listed Service at the
// destination's servers. Before then, a Service selects the destination's
// labels only by those both sides share.
func (r *StorageMigrationReconciler) servicesMoved(ctx context.Context, m *infrav1alpha1.StorageMigration) (bool, error) {
	destination := &appsv1.Deployment{}
	if err := r.Reader.Get(ctx, deploymentKey(m, m.Spec.Destination), destination); err != nil {
		return false, err
	}
	for _, ref := range m.Spec.ServiceRefs {
		svc := &corev1.Service{}
		if err := r.Reader.Get(ctx, types.NamespacedName{Namespace: m.Namespace, Name: ref.Name}, svc); err != nil {
			return false, err
		}
		if maps.Equal(svc.Spec.Selector, destination.Spec.Selector.MatchLabels) {
			return true, nil
		}
	}
	return false, nil
}

// aborting reports whether an abort started, so the move never resumes,
// whether or not spec.abort is still set.
func aborting(m *infrav1alpha1.StorageMigration) bool {
	c := meta.FindStatusCondition(m.Status.Conditions, infrav1alpha1.ConditionAborted)
	return c != nil && c.Reason != reasonTooLate
}

// timedOut returns the phase, Copy or Start, that has run longer than the spec
// allows, or "" if neither has.
func timedOut(m *infrav1alpha1.StorageMigration) infrav1alpha1.StorageMigrationPhase {
	for _, p := range []struct {
		phase   infrav1alpha1.StorageMigrationPhase
		timeout time.Duration
	}{
		{infrav1alpha1.PhaseCopy, m.Spec.CopyTimeout.Duration},
		{infrav1alpha1.PhaseStart, m.Spec.StartTimeout.Duration},
	} {
		if deadline, ok := phaseDeadline(m, p.phase, p.timeout); ok && !time.Now().Before(deadline) {
			return p.phase
		}
	}
	return ""
}

// failedWhileHeld returns the phase, from ReadOnly through Switch, that failed
// and waits for an operator while writes are held, or "" if none has.
func failedWhileHeld(m *infrav1alpha1.StorageMigration) infrav1alpha1.StorageMigrationPhase {
	for _, p := range heldPhases {
		if c := meta.FindStatusCondition(m.Status.Conditions, string(p)); c != nil && c.Status == metav1.ConditionFalse {
			return p
		}
	}
	return ""
}

// heldPhases are the phases that run while the source's writes are held.
var heldPhases = []infrav1alpha1.StorageMigrationPhase{infrav1alpha1.PhaseReadOnly, infrav1alpha1.PhaseCopy, infrav1alpha1.PhaseStart, infrav1alpha1.PhaseSwitch}

func holdsWrites(p infrav1alpha1.StorageMigrationPhase) bool { return slices.Contains(heldPhases, p) }

// phaseDeadline returns when phase runs out of timeout, counted from when its
// condition became Unknown, and false while it isn't running or has no limit.
func phaseDeadline(m *infrav1alpha1.StorageMigration, phase infrav1alpha1.StorageMigrationPhase, timeout time.Duration) (time.Time, bool) {
	c := meta.FindStatusCondition(m.Status.Conditions, string(phase))
	if timeout <= 0 || c == nil || c.Status != metav1.ConditionUnknown {
		return time.Time{}, false
	}
	return c.LastTransitionTime.Add(timeout), true
}

// undo runs the steps of an abort, and returns how long to wait before looking
// again while one can't finish yet.
func (r *StorageMigrationReconciler) undo(ctx context.Context, m *infrav1alpha1.StorageMigration) (time.Duration, error) {
	key := client.ObjectKeyFromObject(m)
	source, destination, err := r.deployments(ctx, m)
	if err != nil {
		return 0, err
	}
	// Switch may have moved Lease writes and some Services to the destination.
	// The destination stops taking Lease writes before the source takes them
	// again.
	if err := r.updateStatus(ctx, key, func(m *infrav1alpha1.StorageMigration) {
		m.Status.DestinationMode = infrav1alpha1.StorageModeReadOnly
	}); err != nil {
		return 0, err
	}
	if err := r.selectServers(ctx, m, source, "Pointing the Service back at the source servers"); err != nil {
		return 0, err
	}
	// Before Leases moved, the destination's servers never took a write, so
	// the abort doesn't wait on them, which a server that never starts could
	// hold up for good.
	// Once the source takes writes again, its Leases are newer than the
	// destination's, so the sync back runs only before.
	if meta.IsStatusConditionTrue(m.Status.Conditions, infrav1alpha1.ConditionLeasesMoved) && m.Status.SourceMode != infrav1alpha1.StorageModeReadWrite {
		if wait, err := r.waitForServers(ctx, m, deploymentKey(m, m.Spec.Destination), 0, leaseWritesStopped); err != nil || wait > 0 {
			return wait, err
		}
		if err := r.checkStorages(ctx, m); err != nil {
			return 0, err
		}
		if err := r.Stores.SyncLeasesToSource(ctx); err != nil {
			return 0, err
		}
	}
	if err := r.updateStatus(ctx, key, func(m *infrav1alpha1.StorageMigration) {
		m.Status.SourceMode = infrav1alpha1.StorageModeReadWrite
	}); err != nil {
		return 0, err
	}
	if err := r.scale(ctx, destination, 0); err != nil {
		return 0, err
	}
	if left, err := r.serversLeft(ctx, destination); err != nil || left > 0 {
		return r.ServerPoll, err
	}
	if wait, err := r.waitForServers(ctx, m, deploymentKey(m, m.Spec.Source), 1, readWrite); err != nil || wait > 0 {
		return wait, err
	}
	if err := r.checkStorages(ctx, m); err != nil {
		return 0, err
	}
	return 0, r.Stores.Reset(ctx, *r.storages)
}

// nextPhase returns m's first phase not yet done.
func nextPhase(m *infrav1alpha1.StorageMigration) (infrav1alpha1.StorageMigrationPhase, bool) {
	for _, phase := range infrav1alpha1.StorageMigrationPhases {
		if !meta.IsStatusConditionTrue(m.Status.Conditions, string(phase)) {
			return phase, true
		}
	}
	return "", false
}

// outcome is what a phase that returns without error did: how long to wait
// before looking again, when it can't finish yet, or what it found.
type outcome struct {
	wait    time.Duration
	message string
}

func (r *StorageMigrationReconciler) run(ctx context.Context, m *infrav1alpha1.StorageMigration, phase infrav1alpha1.StorageMigrationPhase) (outcome, error) {
	waitFor := func(wait time.Duration, err error) (outcome, error) { return outcome{wait: wait}, err }
	switch phase {
	case infrav1alpha1.PhasePreflight:
		message, err := r.preflight(ctx, m)
		return outcome{message: message}, err
	case infrav1alpha1.PhaseReadOnly:
		return waitFor(r.readOnly(ctx, m))
	case infrav1alpha1.PhaseCopy:
		message, err := r.copy(ctx, m)
		return outcome{message: message}, err
	case infrav1alpha1.PhaseStart:
		return waitFor(r.start(ctx, m))
	case infrav1alpha1.PhaseSwitch:
		return waitFor(r.switchServers(ctx, m))
	case infrav1alpha1.PhaseDrain:
		return waitFor(r.drain(ctx, m))
	case infrav1alpha1.PhaseCheck:
		return outcome{}, r.check(ctx, m)
	case infrav1alpha1.PhaseAllowWrites:
		return waitFor(r.allowWrites(ctx, m))
	case infrav1alpha1.PhaseFinish:
		wait, message, err := r.finish(ctx, m)
		return outcome{wait: wait, message: message}, err
	}
	return outcome{}, needsOperator("unknown phase %q", phase)
}

// preflight checks what the move needs while writes still work: the cutover
// may do what the move needs, the source's servers follow this move, agree on
// their version and on the etcd prefix this move reads, serve from the move's
// source storage and shut down in time, the destination has no servers yet
// and its pods will follow the move, the Deployments don't overlap, the
// source isn't rolling out, every listed Service routes to the source's
// servers, etcd was backed up recently, the revision buffer covers the
// source's writes, and both storages can take the move. Last, it suspends the
// Flux Kustomizations that would undo the move. It says what it found and
// did, and what would make the move slower.
func (r *StorageMigrationReconciler) preflight(ctx context.Context, m *infrav1alpha1.StorageMigration) (string, error) {
	if err := r.checkAccess(ctx, m); err != nil {
		return "", err
	}
	states, err := r.states(ctx, m, deploymentKey(m, m.Spec.Source))
	if err != nil {
		return "", err
	}
	if len(states) == 0 {
		return "", errors.New("no source server reports its state yet")
	}
	if err := r.checkServers(m, states, nil); err != nil {
		return "", err
	}
	source, destination, err := r.deployments(ctx, m)
	if err != nil {
		return "", err
	}
	var warnings []string
	for _, check := range []func() ([]string, error){
		func() ([]string, error) { return checkShutdown(source, states) },
		func() ([]string, error) { return checkDestination(m, destination) },
	} {
		w, err := check()
		if err != nil {
			return "", err
		}
		warnings = append(warnings, w...)
	}
	if replicas := ptr.Deref(destination.Spec.Replicas, 1); replicas > 0 {
		return "", needsOperator("the destination Deployment %s has %d servers; scale it to 0 first, since a server that starts before Copy keeps the revisions it read then", destination.Name, replicas)
	}
	if left, err := r.serversLeft(ctx, destination); err != nil {
		return "", err
	} else if left > 0 {
		return "", needsOperator("%d of the destination Deployment %s's servers are still stopping; start the move once they're gone", left, destination.Name)
	}
	if slices.Contains(m.Spec.Gates, infrav1alpha1.PhaseDrain) {
		warnings = append(warnings, "the Drain gate keeps the source's servers up past Switch, where the floor isn't checked again until Check; lift it soon after Switch")
	}
	if st, replicas := source.Status, ptr.Deref(source.Spec.Replicas, 1); st.ObservedGeneration < source.Generation ||
		st.UpdatedReplicas != replicas || st.Replicas != replicas || st.ReadyReplicas != replicas {
		return "", needsOperator("the source Deployment %s is rolling out (%d of %d replicas updated, %d in all); start the move once it's done",
			source.Name, st.UpdatedReplicas, replicas, st.Replicas)
	}
	if err := r.checkServices(ctx, m, source); err != nil {
		return "", err
	}
	flux, err := r.fluxToSuspend(ctx, m, source, destination)
	if err != nil {
		return "", err
	}
	if b := m.Spec.EtcdBackup; b != nil {
		if err := r.checkBackup(ctx, b); err != nil {
			return "", err
		}
	}
	moves, err := r.checkRevisionBuffer(ctx, m, source)
	if err != nil {
		return "", err
	}
	found, err := r.Stores.Preflight(ctx)
	if err != nil {
		return "", err
	}
	suspended, err := r.suspendFlux(ctx, m, flux)
	if err != nil {
		return "", err
	}
	said := append([]string{found, moves, suspended}, warnings...)
	return strings.Join(slices.DeleteFunc(said, func(s string) bool { return s == "" }), "; "), nil
}

// checkServers fails unless every server follows this move, keeps shared
// resources under the etcd prefix this move reads, runs the same version as
// the first source server, and serves the storage the move names for its
// side.
func (r *StorageMigrationReconciler) checkServers(m *infrav1alpha1.StorageMigration, sources, destinations []ServerState) error {
	sides := []struct {
		name    string
		storage infrav1alpha1.StorageType
		id      string
		servers []ServerState
	}{
		{"source", m.Spec.Source.Type, r.storages.Source, sources},
		{"destination", m.Spec.Destination.Type, r.storages.Destination, destinations},
	}
	if len(sources) == 0 {
		return errors.New("no source server reports its state")
	}
	migration := m.Namespace + "/" + m.Name
	for _, side := range sides {
		for _, s := range side.servers {
			switch s.Migration {
			case migration:
			case "":
				return needsOperator("server %s doesn't report the storage migration it follows; it runs a version older than the move needs", s.Name)
			default:
				return needsOperator("server %s follows storage migration %s, not %s", s.Name, s.Migration, migration)
			}
			if layout, err := NewEtcdLayout(s.EtcdPrefix); err != nil || layout != r.EtcdLayout {
				return needsOperator("server %s keeps shared resources under etcd prefix %q, and this move reads %q", s.Name, s.EtcdPrefix, r.EtcdLayout.shared)
			}
			if s.Version != sources[0].Version {
				return needsOperator("server %s runs version %s, and the source's %s", s.Name, s.Version, sources[0].Version)
			}
			switch {
			case s.Storage == "":
				return needsOperator("server %s doesn't report the storage it serves from; it runs a version older than the move needs", s.Name)
			case !strings.EqualFold(s.Storage, string(side.storage)):
				return needsOperator("server %s serves from %s, and this move's %s is %s; check the Deployments the move names", s.Name, s.Storage, side.name, side.storage)
			case s.StorageID != side.id:
				return needsOperator("server %s reaches %s, and this move's %s is %s; check the storage flags of the Deployment and the cutover", s.Name, s.StorageID, side.name, side.id)
			}
			if side.name == "destination" && side.storage == infrav1alpha1.StorageTypeCockroachDB && m.Status.RevisionFloor != 0 && s.RevisionFloor != m.Status.RevisionFloor {
				return needsOperator("server %s started at revision floor %d, and the copy set %d", s.Name, s.RevisionFloor, m.Status.RevisionFloor)
			}
		}
	}
	return nil
}

// checkBackup fails unless a Job of the backup CronJob completed within its
// maximum age.
func (r *StorageMigrationReconciler) checkBackup(ctx context.Context, b *infrav1alpha1.StorageMigrationBackup) error {
	jobs := &batchv1.JobList{}
	if err := r.Reader.List(ctx, jobs, client.InNamespace(b.Namespace)); err != nil {
		return err
	}
	since := time.Now().Add(-b.MaxAge.Duration)
	for _, job := range jobs.Items {
		owned := slices.ContainsFunc(job.OwnerReferences, func(o metav1.OwnerReference) bool { return o.Kind == "CronJob" && o.Name == b.CronJobName })
		complete := slices.ContainsFunc(job.Status.Conditions, func(c batchv1.JobCondition) bool {
			return c.Type == batchv1.JobComplete && c.Status == corev1.ConditionTrue
		})
		if owned && complete && job.Status.CompletionTime != nil && job.Status.CompletionTime.After(since) {
			return nil
		}
	}
	return needsOperator("no Job of CronJob %s/%s completed in the last %s; back etcd up before the move", b.Namespace, b.CronJobName, b.MaxAge.Duration)
}

// readOnly makes both sides read-only, waits until no source server has a
// write under way, and records the source's revision then. It never reads the
// revision again once recorded, since the source's revision keeps moving with
// other writers.
func (r *StorageMigrationReconciler) readOnly(ctx context.Context, m *infrav1alpha1.StorageMigration) (time.Duration, error) {
	key := client.ObjectKeyFromObject(m)
	if err := r.updateStatus(ctx, key, func(m *infrav1alpha1.StorageMigration) {
		m.Status.SourceMode = infrav1alpha1.StorageModeReadOnlyExceptLeases
		m.Status.DestinationMode = infrav1alpha1.StorageModeReadOnly
	}); err != nil {
		return 0, err
	}
	if wait, err := r.waitForServers(ctx, m, deploymentKey(m, m.Spec.Source), 1, writesStopped); err != nil || wait > 0 {
		return wait, err
	}
	if m.Status.Revision != 0 {
		return 0, nil
	}
	rev, err := r.Stores.SourceRevision(ctx)
	if err != nil {
		return 0, err
	}
	return 0, r.updateStatus(ctx, key, func(m *infrav1alpha1.StorageMigration) {
		if m.Status.Revision == 0 {
			m.Status.Revision = rev
		}
	})
}

// waitForServers returns how long to wait before looking again until
// deployment has at least want servers, and each is as ready says.
func (r *StorageMigrationReconciler) waitForServers(ctx context.Context, m *infrav1alpha1.StorageMigration, deployment types.NamespacedName,
	want int, ready func(ServerState) bool) (time.Duration, error) {
	states, err := r.states(ctx, m, deployment)
	if err != nil {
		return 0, err
	}
	if len(states) < want || slices.ContainsFunc(states, func(s ServerState) bool { return !ready(s) }) {
		klog.V(2).InfoS("Waiting for the servers", "deployment", deployment, "want", want, "servers", states)
		return r.ServerPoll, nil
	}
	return 0, nil
}

// What a phase waits for each server to report.
var (
	writesStopped      = func(s ServerState) bool { return s.WritesStopped }
	readWrite          = func(s ServerState) bool { return !s.ReadOnly }
	leaseWritesStopped = func(s ServerState) bool { return s.LeaseWritesStopped }
	leaseWrites        = func(s ServerState) bool { return s.LeaseWrites }
)

// states reads deployment's servers, and records them in m's status when
// they changed.
func (r *StorageMigrationReconciler) states(ctx context.Context, m *infrav1alpha1.StorageMigration, deployment types.NamespacedName) ([]ServerState, error) {
	states, err := r.Servers.States(ctx, deployment)
	if err != nil {
		return nil, err
	}
	servers := slices.DeleteFunc(slices.Clone(m.Status.Servers), func(s infrav1alpha1.StorageMigrationServer) bool { return s.Deployment == deployment.Name })
	for _, s := range states {
		servers = append(servers, infrav1alpha1.StorageMigrationServer{
			Name: s.Name, Deployment: deployment.Name, ReadOnly: s.ReadOnly, WritesInFlight: s.WritesInFlight,
			LeaseWrites: s.LeaseWrites, LeaseWritesInFlight: s.LeaseWritesInFlight, Version: s.Version,
		})
	}
	slices.SortFunc(servers, func(a, b infrav1alpha1.StorageMigrationServer) int { return strings.Compare(a.Name, b.Name) })
	if slices.Equal(servers, m.Status.Servers) {
		return states, nil
	}
	m.Status.Servers = servers
	return states, r.updateStatus(ctx, client.ObjectKeyFromObject(m), func(latest *infrav1alpha1.StorageMigration) {
		latest.Status.Servers = servers
	})
}

// copy imports the source at the recorded revision, unless an import already
// set the floor, then compares the copy. It never imports twice: a copy that
// doesn't match stops the move for an operator. A copy still under way at the
// CopyTimeout is canceled, and the move then aborts.
func (r *StorageMigrationReconciler) copy(ctx context.Context, m *infrav1alpha1.StorageMigration) (string, error) {
	rev := m.Status.Revision
	if rev == 0 {
		return "", needsOperator("no revision recorded to copy at")
	}
	key := client.ObjectKeyFromObject(m)
	if c := meta.FindStatusCondition(m.Status.Conditions, string(infrav1alpha1.PhaseCopy)); c == nil || c.Status != metav1.ConditionUnknown {
		if err := r.setCondition(ctx, key, string(infrav1alpha1.PhaseCopy), metav1.ConditionUnknown,
			"Copying", fmt.Sprintf("Copying the source at revision %d", rev)); err != nil {
			return "", err
		}
		var err error
		if m, err = r.get(ctx, key); err != nil {
			return "", err
		}
	}
	if deadline, ok := phaseDeadline(m, infrav1alpha1.PhaseCopy, m.Spec.CopyTimeout.Duration); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}
	floor := rev + m.Spec.RevisionBuffer
	existing, imported, err := r.Stores.ImportedFloor(ctx)
	start := time.Now()
	switch {
	case err != nil:
		return "", err
	case imported && existing != floor:
		return "", needsOperator("the destination holds floor %d from another import, and this move's is %d", existing, floor)
	case !imported:
		if err := r.Stores.Import(ctx, rev, floor, *r.storages); err != nil {
			return "", err
		}
	}
	copied := time.Since(start)
	n, err := r.compare(ctx, rev)
	if err != nil {
		return "", err
	}
	message := fmt.Sprintf("Copied in %s and compared %d objects in %s", copied.Round(100*time.Millisecond), n,
		(time.Since(start) - copied).Round(100*time.Millisecond))
	return message, r.updateStatus(ctx, client.ObjectKeyFromObject(m), func(m *infrav1alpha1.StorageMigration) {
		m.Status.RevisionFloor = floor
	})
}

// start scales the destination to as many servers as the source had, and
// waits until they are ready and read-only.
func (r *StorageMigrationReconciler) start(ctx context.Context, m *infrav1alpha1.StorageMigration) (time.Duration, error) {
	if c := meta.FindStatusCondition(m.Status.Conditions, string(infrav1alpha1.PhaseStart)); c == nil || c.Status != metav1.ConditionUnknown {
		if err := r.setCondition(ctx, client.ObjectKeyFromObject(m), string(infrav1alpha1.PhaseStart), metav1.ConditionUnknown,
			"Waiting", "Waiting for the destination's servers to be ready"); err != nil {
			return 0, err
		}
	}
	source, destination, err := r.deployments(ctx, m)
	if err != nil {
		return 0, err
	}
	replicas := m.Status.SourceReplicas
	if replicas == 0 {
		replicas = ptr.Deref(source.Spec.Replicas, 1)
		if replicas == 0 {
			return 0, needsOperator("the source Deployment %s has no replicas to match", source.Name)
		}
		if err := r.updateStatus(ctx, client.ObjectKeyFromObject(m), func(m *infrav1alpha1.StorageMigration) {
			if m.Status.SourceReplicas == 0 {
				m.Status.SourceReplicas = replicas
			}
		}); err != nil {
			return 0, err
		}
	}
	// The Services may select the destination's servers too, by labels both
	// share, so they select only the source's before those servers start.
	if err := r.selectServers(ctx, m, source, "Narrowing the Service to the source servers"); err != nil {
		return 0, err
	}
	if err := r.scale(ctx, destination, replicas); err != nil {
		return 0, err
	}
	st := destination.Status
	if st.ObservedGeneration < destination.Generation || st.UpdatedReplicas < replicas || st.ReadyReplicas < replicas {
		klog.V(2).InfoS("Waiting for the destination servers to be ready", "deployment", destination.Name, "ready", st.ReadyReplicas, "want", replicas)
		return r.ServerPoll, nil
	}
	if wait, err := r.waitForServers(ctx, m, client.ObjectKeyFromObject(destination), int(replicas), writesStopped); err != nil || wait > 0 {
		return wait, err
	}
	sources, err := r.states(ctx, m, client.ObjectKeyFromObject(source))
	if err != nil {
		return 0, err
	}
	destinations, err := r.states(ctx, m, client.ObjectKeyFromObject(destination))
	if err != nil {
		return 0, err
	}
	return 0, r.checkServers(m, sources, destinations)
}

// switchServers moves Lease writes from the source's servers to the
// destination's, then points every listed Service at the destination's
// servers. The source stops taking Lease writes before the destination starts,
// since two leader election candidates, each on one side, would otherwise
// each hold a Lease. The source's servers keep the connections they hold until
// Drain, and a leader still on them can't renew.
func (r *StorageMigrationReconciler) switchServers(ctx context.Context, m *infrav1alpha1.StorageMigration) (time.Duration, error) {
	key := client.ObjectKeyFromObject(m)
	_, destination, err := r.deployments(ctx, m)
	if err != nil {
		return 0, err
	}
	if err := checkDestinationScaled(m, destination); err != nil {
		return 0, err
	}
	// The hold comes before Lease writes move, so watches on the source's
	// servers miss none of them.
	if c := meta.FindStatusCondition(m.Status.Conditions, string(infrav1alpha1.PhaseReadOnly)); c != nil && m.Status.SourceMode != infrav1alpha1.StorageModeReadOnly {
		if wait := time.Until(c.LastTransitionTime.Add(r.SourceWatchHold)); wait > 0 {
			klog.V(2).InfoS("Holding the source's watches open until each had a bookmark", "wait", wait)
			return wait, nil
		}
	}
	// The source's Leases are final once it stops taking Lease writes, and the
	// destination's are as the copy left them. Syncing again once the
	// destination takes Lease writes would undo those.
	if !meta.IsStatusConditionTrue(m.Status.Conditions, infrav1alpha1.ConditionLeasesMoved) {
		if wait, err := r.handOverLeases(ctx, m); err != nil || wait > 0 {
			return wait, err
		}
	} else if err := r.updateStatus(ctx, key, func(m *infrav1alpha1.StorageMigration) {
		m.Status.SourceMode = infrav1alpha1.StorageModeReadOnly
	}); err != nil {
		return 0, err
	}
	if wait, err := r.waitForServers(ctx, m, deploymentKey(m, m.Spec.Destination), int(m.Status.SourceReplicas), leaseWrites); err != nil || wait > 0 {
		return wait, err
	}
	return 0, r.selectServers(ctx, m, destination, "Pointing the Service at the destination servers")
}

// handOverLeases stops the source's Lease writes, syncs its Leases to the
// destination, and lets the destination take Lease writes. No leader can renew
// in between, so it checks the floor before it starts, and on any failure
// gives the source its Lease writes back, so leaders keep their Leases while
// an operator looks.
func (r *StorageMigrationReconciler) handOverLeases(ctx context.Context, m *infrav1alpha1.StorageMigration) (time.Duration, error) {
	key := client.ObjectKeyFromObject(m)
	if m.Status.SourceMode != infrav1alpha1.StorageModeReadOnly {
		if _, err := r.checkFloor(ctx, m); err != nil {
			return 0, err
		}
		// A write its caller gave up on can still land after the freeze, which
		// the copy then lacks. The move can still abort here.
		changed, err := r.Stores.SourceChanges(ctx)
		if err != nil {
			return 0, err
		}
		if len(changed) > 0 {
			return 0, needsOperator("%d keys changed in the source since the copy at revision %d, such as %s", len(changed), m.Status.Revision, changed[0])
		}
		if err := r.updateStatus(ctx, key, func(m *infrav1alpha1.StorageMigration) {
			m.Status.SourceMode = infrav1alpha1.StorageModeReadOnly
		}); err != nil {
			return 0, err
		}
	}
	wait, err := r.syncLeases(ctx, m)
	if err != nil {
		klog.InfoS("Giving the source's servers their Lease writes back", "storageMigration", key, "err", err)
		return 0, errors.Join(err, r.updateStatus(ctx, key, func(m *infrav1alpha1.StorageMigration) {
			m.Status.SourceMode = infrav1alpha1.StorageModeReadOnlyExceptLeases
		}))
	}
	return wait, nil
}

// syncLeases waits until the source's servers take no Lease write, syncs
// their Leases to the destination, and lets the destination take Lease writes.
func (r *StorageMigrationReconciler) syncLeases(ctx context.Context, m *infrav1alpha1.StorageMigration) (time.Duration, error) {
	if wait, err := r.waitForServers(ctx, m, deploymentKey(m, m.Spec.Source), 0, leaseWritesStopped); err != nil || wait > 0 {
		return wait, err
	}
	// The source's revision is final but for other writers to its storage,
	// and the move can still abort, which it can't once the destination
	// issues revisions from the floor.
	if _, err := r.checkFloor(ctx, m); err != nil {
		return 0, err
	}
	if err := r.Stores.SyncLeasesToDestination(ctx); err != nil {
		return 0, err
	}
	return 0, r.updateStatus(ctx, client.ObjectKeyFromObject(m), func(m *infrav1alpha1.StorageMigration) {
		m.Status.DestinationMode = infrav1alpha1.StorageModeReadOnlyExceptLeases
		meta.SetStatusCondition(&m.Status.Conditions, metav1.Condition{
			Type: infrav1alpha1.ConditionLeasesMoved, Status: metav1.ConditionTrue, Reason: "Synced",
			Message: "The destination holds the source's Leases and takes Lease writes", ObservedGeneration: m.Generation,
		})
	})
}

// selectServers sets every listed Service's selector to d's labels.
func (r *StorageMigrationReconciler) selectServers(ctx context.Context, m *infrav1alpha1.StorageMigration, d *appsv1.Deployment, message string) error {
	want := d.Spec.Selector.MatchLabels
	for _, ref := range m.Spec.ServiceRefs {
		svc := &corev1.Service{}
		if err := r.Reader.Get(ctx, types.NamespacedName{Namespace: m.Namespace, Name: ref.Name}, svc); err != nil {
			return err
		}
		if maps.Equal(svc.Spec.Selector, want) {
			continue
		}
		patch := client.MergeFrom(svc.DeepCopy())
		svc.Spec.Selector = want
		klog.InfoS(message, "service", svc.Name, "selector", want)
		if err := r.Client.Patch(ctx, svc, patch); err != nil {
			return err
		}
	}
	return nil
}

// checkServices fails unless every listed Service exists and selects the
// source's servers, so narrowing it to the source's labels changes nothing.
func (r *StorageMigrationReconciler) checkServices(ctx context.Context, m *infrav1alpha1.StorageMigration, source *appsv1.Deployment) error {
	for _, ref := range m.Spec.ServiceRefs {
		svc := &corev1.Service{}
		err := r.Reader.Get(ctx, types.NamespacedName{Namespace: m.Namespace, Name: ref.Name}, svc)
		switch {
		case apierrors.IsNotFound(err):
			return needsOperator("Service %s doesn't exist", ref.Name)
		case err != nil:
			return err
		case len(svc.Spec.Selector) == 0 || !labels.SelectorFromSet(svc.Spec.Selector).Matches(labels.Set(source.Spec.Template.Labels)):
			return needsOperator("Service %s selects %v, which doesn't select the source Deployment %s's servers", ref.Name, svc.Spec.Selector, source.Name)
		}
	}
	return nil
}

// drain scales the source to no servers and waits until none is left. Each
// server gets the grace period its pod spec gives it.
func (r *StorageMigrationReconciler) drain(ctx context.Context, m *infrav1alpha1.StorageMigration) (time.Duration, error) {
	if err := r.checkSwitched(ctx, m, false); err != nil {
		return 0, err
	}
	source, _, err := r.deployments(ctx, m)
	if err != nil {
		return 0, err
	}
	if err := r.scale(ctx, source, 0); err != nil {
		return 0, err
	}
	// A server stops listening once its shutdown delay ends, and from then
	// on takes no new request, so none can read the source after the
	// destination takes writes. Its open watches drain while writes go on,
	// and Finish waits for it to exit.
	listening, err := r.Servers.Listening(ctx, deploymentKey(m, m.Spec.Source))
	if err != nil || len(listening) > 0 {
		klog.V(2).InfoS("Waiting for the source's servers to stop listening", "servers", listening)
		return r.ServerPoll, err
	}
	return 0, nil
}

// serversLeft returns how many of d's pods are left, stopping or not.
func (r *StorageMigrationReconciler) serversLeft(ctx context.Context, d *appsv1.Deployment) (int, error) {
	pods := &corev1.PodList{}
	if err := r.Reader.List(ctx, pods, client.InNamespace(d.Namespace), client.MatchingLabels(d.Spec.Selector.MatchLabels)); err != nil {
		return 0, err
	}
	// An evicted pod stays, Failed, until something deletes it, and serves
	// nothing.
	n := 0
	for _, pod := range pods.Items {
		if !terminated(&pod) {
			n++
		}
	}
	if n > 0 {
		klog.V(2).InfoS("Waiting for servers to stop", "deployment", d.Name, "left", n)
	}
	return n, nil
}

// deployments returns the source's and the destination's Deployments, which
// must each select their servers by labels alone, and neither the other's.
func (r *StorageMigrationReconciler) deployments(ctx context.Context, m *infrav1alpha1.StorageMigration) (source, destination *appsv1.Deployment, err error) {
	source, destination = &appsv1.Deployment{}, &appsv1.Deployment{}
	if err := r.Reader.Get(ctx, deploymentKey(m, m.Spec.Source), source); err != nil {
		return nil, nil, err
	}
	if err := r.Reader.Get(ctx, deploymentKey(m, m.Spec.Destination), destination); err != nil {
		return nil, nil, err
	}
	for _, d := range []*appsv1.Deployment{source, destination} {
		if sel := d.Spec.Selector; len(sel.MatchLabels) == 0 || len(sel.MatchExpressions) > 0 {
			return nil, nil, needsOperator("Deployment %s must select its pods by matchLabels alone", d.Name)
		}
	}
	selects := func(d, other *appsv1.Deployment) bool {
		return labels.SelectorFromSet(d.Spec.Selector.MatchLabels).Matches(labels.Set(other.Spec.Template.Labels))
	}
	if selects(source, destination) || selects(destination, source) {
		return nil, nil, needsOperator("Deployments %s and %s select each other's pods", source.Name, destination.Name)
	}
	return source, destination, nil
}

func (r *StorageMigrationReconciler) scale(ctx context.Context, d *appsv1.Deployment, replicas int32) error {
	if ptr.Deref(d.Spec.Replicas, 1) == replicas {
		return nil
	}
	patch := client.MergeFrom(d.DeepCopy())
	d.Spec.Replicas = &replicas
	klog.InfoS("Scaling API servers", "deployment", d.Name, "replicas", replicas)
	return r.Client.Patch(ctx, d, patch)
}

func deploymentKey(m *infrav1alpha1.StorageMigration, side infrav1alpha1.StorageMigrationEndpoint) types.NamespacedName {
	return types.NamespacedName{Namespace: m.Namespace, Name: side.DeploymentRef.Name}
}

// finish removes what the move left behind, which can include the source's
// objects, so it confirms no source server is left first.
func (r *StorageMigrationReconciler) finish(ctx context.Context, m *infrav1alpha1.StorageMigration) (time.Duration, string, error) {
	if err := r.checkSwitched(ctx, m, true); err != nil {
		return 0, "", err
	}
	source, _, err := r.deployments(ctx, m)
	if err != nil {
		return 0, "", err
	}
	// The source's servers still serve watches from the source while they
	// drain, so its objects stay until the last one exits.
	if left, err := r.serversLeft(ctx, source); err != nil || left > 0 {
		return r.ServerPoll, "", err
	}
	message, err := r.Stores.Finish(ctx, *r.storages)
	return 0, message + resumeFlux(m, "once Git names the destination's servers"), err
}

// resumeFlux tells an operator to resume the Flux Kustomizations Preflight
// suspended, and when.
func resumeFlux(m *infrav1alpha1.StorageMigration, when string) string {
	if len(m.Status.SuspendedKustomizations) == 0 {
		return ""
	}
	return fmt.Sprintf("; resume Flux Kustomizations %s %s", strings.Join(m.Status.SuspendedKustomizations, ", "), when)
}

// check confirms the source's revision is still below the floor, so no client
// holds a revision the destination could also issue, and that both storages
// still hold the same objects, so nothing wrote to either since the copy.
func (r *StorageMigrationReconciler) check(ctx context.Context, m *infrav1alpha1.StorageMigration) error {
	if err := r.checkSwitched(ctx, m, true); err != nil {
		return err
	}
	rev, err := r.checkFloor(ctx, m)
	if err != nil {
		return err
	}
	_, err = r.compare(ctx, rev)
	return err
}

// checkFloor returns the source's revision, and fails once it reaches the
// floor, where a client could hold a revision the destination also issues.
func (r *StorageMigrationReconciler) checkFloor(ctx context.Context, m *infrav1alpha1.StorageMigration) (int64, error) {
	rev, err := r.Stores.SourceRevision(ctx)
	if err != nil {
		return 0, err
	}
	if rev >= m.Status.RevisionFloor {
		return 0, needsOperator("the source's revision %d reached the floor %d", rev, m.Status.RevisionFloor)
	}
	return rev, nil
}

// allowWrites makes the destination read-write, and waits until its servers
// are.
func (r *StorageMigrationReconciler) allowWrites(ctx context.Context, m *infrav1alpha1.StorageMigration) (time.Duration, error) {
	if err := r.checkSwitched(ctx, m, true); err != nil {
		return 0, err
	}
	if err := r.updateStatus(ctx, client.ObjectKeyFromObject(m), func(m *infrav1alpha1.StorageMigration) {
		m.Status.DestinationMode = infrav1alpha1.StorageModeReadWrite
	}); err != nil {
		return 0, err
	}
	return r.waitForServers(ctx, m, deploymentKey(m, m.Spec.Destination), 1, readWrite)
}

// maxReportedDifferences is how many differences a failure names.
const maxReportedDifferences = 10

func (r *StorageMigrationReconciler) compare(ctx context.Context, rev int64) (int, error) {
	n, diffs, err := r.Stores.Compare(ctx, rev)
	if err != nil {
		return 0, err
	}
	if len(diffs) == 0 {
		klog.InfoS("The destination holds the source's objects", "objects", n, "revision", rev)
		return n, nil
	}
	names := make([]string, 0, maxReportedDifferences)
	for _, d := range diffs[:min(len(diffs), maxReportedDifferences)] {
		names = append(names, d.String())
	}
	return n, needsOperator("%d of %d objects at revision %d differ in the destination: %s", len(diffs), n, rev, strings.Join(names, "; "))
}

func (r *StorageMigrationReconciler) get(ctx context.Context, key types.NamespacedName) (*infrav1alpha1.StorageMigration, error) {
	m := &infrav1alpha1.StorageMigration{}
	if err := r.Reader.Get(ctx, key, m); err != nil {
		return m, err
	}
	if r.UID != "" && m.UID != r.UID {
		return m, fmt.Errorf("%w: its UID is %s, not %s", errReplaced, m.UID, r.UID)
	}
	return m, nil
}

// errReplaced is a StorageMigration made again under the name of the one the
// cutover runs.
var errReplaced = errors.New("another StorageMigration took its name")

// updateStatus applies change to the latest status.
func (r *StorageMigrationReconciler) updateStatus(ctx context.Context, key types.NamespacedName, change func(*infrav1alpha1.StorageMigration)) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		m, err := r.get(ctx, key)
		if err != nil {
			return err
		}
		change(m)
		return r.Client.Status().Update(ctx, m)
	})
}

func (r *StorageMigrationReconciler) setCondition(ctx context.Context, key types.NamespacedName, condition string,
	status metav1.ConditionStatus, reason, message string) error {
	return r.updateStatus(ctx, key, func(m *infrav1alpha1.StorageMigration) {
		meta.SetStatusCondition(&m.Status.Conditions, metav1.Condition{
			Type: condition, Status: status, Reason: reason, Message: message, ObservedGeneration: m.Generation,
		})
	})
}
