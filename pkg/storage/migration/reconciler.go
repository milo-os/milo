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
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"go.miloapis.com/milo/internal/apiserver/storage/storagemode"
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
	// ModeChange is the StorageMigration's count of mode changes when the
	// server took its mode.
	ModeChange int64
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
	// EncryptionConfig is the hash of the server's encryption config, or
	// "none".
	EncryptionConfig string
	// StorageID is the storage the server reaches, as EtcdIdentity or
	// cockroach.DatabaseIdentity name it, and RevisionFloor the floor a
	// CockroachDB-backed server read when it started.
	StorageID     string
	RevisionFloor int64
}

// Servers reports the API servers of a Deployment.
type Servers interface {
	States(ctx context.Context, deployment types.NamespacedName) ([]ServerState, error)
	// ReadyStates is States of the Deployment's ready servers only, the ones
	// Services route to.
	ReadyStates(ctx context.Context, deployment types.NamespacedName) ([]ServerState, error)
	// Listening names the Deployment's servers that may still take a new
	// request: each but one that is shutting down and has closed its port.
	Listening(ctx context.Context, deployment types.NamespacedName) ([]string, error)
	// Serving reports whether each of the Deployment's running servers takes
	// writes and which StorageMigration it follows, if any. Unlike States, it
	// covers servers that follow none, and one whose metrics don't answer has
	// Err set. A Deployment that is gone has none.
	Serving(ctx context.Context, deployment types.NamespacedName) ([]Serving, error)
}

// Serving is whether an API server takes writes, and the StorageMigration it
// follows, as <namespace>/<name>, or "" for none. Ready is whether its pod is
// ready, and Err why its metrics couldn't be read, when they couldn't.
type Serving struct {
	Name, Migration string
	Writes, Ready   bool
	Err             error
}

// Stores are the storages a move copies between.
type Stores interface {
	// SourceRevision returns the source's current revision. Given a cut from
	// PresyncLeases, it may read only the projects the cut holds.
	SourceRevision(ctx context.Context, cut LeaseCut) (int64, error)
	// PassDestination raises the source's revision past every one the
	// destination gave out, once the destination takes no write.
	PassDestination(ctx context.Context) error
	// ImportedFloor returns the floor an import set in the destination, and
	// whether one did.
	ImportedFloor(ctx context.Context) (int64, bool, error)
	// Import copies the source's objects at rev, where every write but a
	// Lease's stopped for good, into the destination, and sets floor.
	Import(ctx context.Context, rev, floor int64, ids StorageIDs) error
	// Compare returns how many objects the source holds at rev and each one
	// the destination doesn't hold alike.
	Compare(ctx context.Context, rev int64) (int, []Difference, error)
	// Preflight checks both storages can take the move, readies the
	// destination for revisions buffer above the source's, and says what it
	// found and did, such as how long reading the source takes.
	Preflight(ctx context.Context, buffer int64) (string, error)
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
	// PresyncLeases makes the destination hold exactly the source's Leases,
	// while the source's servers may still renew them, and returns what it
	// synced. Once neither side takes Lease writes, SyncLeaseChanges writes
	// to the destination what changed in the source since, or fails with
	// errCutGone when it can't tell.
	PresyncLeases(ctx context.Context) (LeaseCut, error)
	SyncLeaseChanges(ctx context.Context, cut LeaseCut) error
	// SyncLeasesToSource makes the source hold exactly the destination's
	// Leases, while neither side takes Lease writes.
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

	// destinationStopping is when the abort started waiting for the
	// destination's servers to stop Lease writes.
	destinationStopping time.Time
	// handoff is the Lease handoff under way, if any.
	handoff *leaseHandoff
	// leaseWritesBack says a handoff gave the source its Lease writes back,
	// and renewalsFrom when every source server took them, so the next
	// handoff waits for leaders to renew.
	leaseWritesBack bool
	renewalsFrom    time.Time

	// storages are what Stores.Identities returned, once read.
	storages *StorageIDs
}

// next runs the reconciler again right away, as it has to once a phase is
// done: its own status writes don't, since only spec changes trigger it.
var next = reconcile.Result{RequeueAfter: time.Millisecond}

// maxRetryBackoff caps how long the reconciler waits to retry after an error.
// A move may hold writes meanwhile, so it retries soon after a passing error
// clears, instead of backing off for minutes as controllers do by default.
const maxRetryBackoff = 5 * time.Second

// retryLimiter backs off retries after errors, up to maxRetryBackoff.
func retryLimiter() workqueue.TypedRateLimiter[reconcile.Request] {
	return workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](5*time.Millisecond, maxRetryBackoff)
}

// SetupWithManager runs the reconciler for the StorageMigrations mgr caches.
func (r *StorageMigrationReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		// The reconciler's own status writes would otherwise requeue it at once,
		// and the server poll would never wait. It requeues itself instead.
		For(&infrav1alpha1.StorageMigration{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		WithOptions(controller.Options{MaxConcurrentReconciles: 1, RateLimiter: retryLimiter()}).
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
	if m.DeletionTimestamp != nil {
		if r.Stop != nil {
			r.Stop(fmt.Errorf("StorageMigration %s is being deleted", req.NamespacedName))
		}
		return reconcile.Result{}, nil
	}
	if !controllerutil.ContainsFinalizer(m, infrav1alpha1.FollowedByServersFinalizer) {
		// Servers can't start without the StorageMigration they follow, so it
		// stays until retire finds none does.
		patch := client.MergeFromWithOptions(m.DeepCopy(), client.MergeFromWithOptimisticLock{})
		controllerutil.AddFinalizer(m, infrav1alpha1.FollowedByServersFinalizer)
		return next, r.Client.Patch(ctx, m, patch)
	}
	if c := meta.FindStatusCondition(m.Status.Conditions, infrav1alpha1.ConditionReady); c != nil && c.Reason == reasonAlreadyMoved {
		klog.InfoS("Leaving alone a storage migration whose move already happened", "storageMigration", req.NamespacedName, "reason", c.Message)
		return reconcile.Result{}, nil
	}
	if m.Status.SourceMode == "" || m.Status.DestinationMode == "" {
		// Servers on each side wait for a mode before they serve. Until the
		// ReadOnly phase, the source stays read-write and the destination
		// read-only.
		if moved, err := r.checkNotMoved(ctx, m); err != nil {
			if !errors.Is(err, errNeedsOperator) {
				return reconcile.Result{}, err
			}
			reason := reasonRefused
			if moved {
				reason = reasonAlreadyMoved
			}
			klog.ErrorS(err, "The storage migration needs an operator", "storageMigration", req.NamespacedName)
			return reconcile.Result{}, errors.Join(reconcile.TerminalError(err),
				r.setCondition(ctx, req.NamespacedName, infrav1alpha1.ConditionReady, metav1.ConditionFalse, reason, err.Error()))
		}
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
	if m.Spec.Abort || r.timedOut(m) != "" || aborting(m) || goingBack(m) {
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
	// A cutover that restarted during the Lease handoff doesn't know what the
	// destination holds, so it gives the source its Lease writes back, before
	// it reaches either storage, and the handoff starts over.
	if c := meta.FindStatusCondition(m.Status.Conditions, infrav1alpha1.ConditionLeasesMoved); c != nil && c.Status == metav1.ConditionUnknown && r.handoff == nil {
		return next, r.giveLeaseWritesBack(ctx, req.NamespacedName, m.Status.ModeChange, errors.New("the cutover restarted during the Lease handoff"))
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
	case errors.Is(err, errFloorPassed):
		// The next reconcile goes back to the source, as nothing else would
		// give writes back.
		klog.ErrorS(err, "Going back to the source", "storageMigration", req.NamespacedName)
		return next, r.setCondition(ctx, req.NamespacedName, string(phase), metav1.ConditionFalse, reasonFloorPassed, err.Error())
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

// reasonAlreadyMoved marks a StorageMigration created after its move had
// finished, which the cutover leaves alone, and reasonRefused one the cutover
// refused to start, which it checks again when it runs again.
const (
	reasonAlreadyMoved = "AlreadyMoved"
	reasonRefused      = "Refused"
)

// checkNotMoved fails unless the servers run as before any move: no ready
// destination server takes writes, the Services don't point at the
// destination, and the source has ready servers, or has replicas waiting for
// their first mode while the destination has none. Setting the starting modes
// on a recreated move that had finished would make its live storage read-only
// and let its retired one take writes. Servers keep the mode they have while a
// StorageMigration gives none but can't start without one, so when only
// destination servers that follow this move take writes, it records the modes
// the servers run, with the AlreadyMoved condition in the same write, and
// reports moved. It changes nothing otherwise.
func (r *StorageMigrationReconciler) checkNotMoved(ctx context.Context, m *infrav1alpha1.StorageMigration) (moved bool, err error) {
	// Only ready servers take requests, and one that isn't ready may wait for
	// the modes this sets before it can start.
	ready := func(deployment types.NamespacedName) ([]Serving, error) {
		servers, err := r.Servers.Serving(ctx, deployment)
		if err != nil {
			return nil, err
		}
		var ready []Serving
		for _, s := range servers {
			if !s.Ready {
				continue
			}
			if s.Err != nil {
				return nil, fmt.Errorf("server %s: %w", s.Name, s.Err)
			}
			ready = append(ready, s)
		}
		return ready, nil
	}
	destination, err := ready(deploymentKey(m, m.Spec.Destination))
	if err != nil {
		return false, err
	}
	source, err := ready(deploymentKey(m, m.Spec.Source))
	if err != nil {
		return false, err
	}
	// A server that follows this move is ready only once it had a mode from
	// it, so only such a server shows the move happened.
	follows := func(s Serving) bool { return s.Migration == client.ObjectKeyFromObject(m).String() }
	writing := func(servers []Serving, match func(Serving) bool) string {
		for _, s := range servers {
			if s.Writes && match(s) {
				return s.Name
			}
		}
		return ""
	}
	stray := writing(destination, func(s Serving) bool { return !follows(s) })
	destinationWriting, sourceWriting := writing(destination, follows), writing(source, func(Serving) bool { return true })
	switch {
	case stray != "":
		return false, needsOperator("destination server %s takes writes but doesn't follow this move, so the move can't tell whether it happened; the modes stay unset. "+
			"Scale down the destination's servers that don't follow it, then run the cutover again", stray)
	case destinationWriting != "" && sourceWriting != "":
		return false, needsOperator("destination server %s and source server %s both take writes, so the move can't tell which storage is live; the modes stay unset. "+
			"Scale down the side that shouldn't serve, then run the cutover again", destinationWriting, sourceWriting)
	case destinationWriting != "":
		err := needsOperator("destination server %s already takes writes and no source server does, so this move already happened; the servers keep their modes, the destination read-write and the source read-only. "+
			"To go back, create a StorageMigration the other way", destinationWriting)
		if werr := r.updateStatus(ctx, client.ObjectKeyFromObject(m), func(m *infrav1alpha1.StorageMigration) {
			m.Status.SourceMode, m.Status.DestinationMode = infrav1alpha1.StorageModeReadOnly, infrav1alpha1.StorageModeReadWrite
			meta.SetStatusCondition(&m.Status.Conditions, metav1.Condition{
				Type: infrav1alpha1.ConditionReady, Status: metav1.ConditionFalse, Reason: reasonAlreadyMoved, Message: err.Error(), ObservedGeneration: m.Generation,
			})
		}); werr != nil {
			return false, werr
		}
		return true, err
	}
	if moved, err := r.servicesMoved(ctx, m); err != nil {
		return false, err
	} else if moved {
		return false, needsOperator("the Services point at the destination's servers, so clients may have seen its revisions and a move may already have happened; the modes stay unset. " +
			"If a move to it finished, go back with a StorageMigration the other way")
	}
	if len(source) > 0 {
		return false, nil
	}
	sourceDeployment, destinationDeployment, err := r.deployments(ctx, m)
	if err != nil {
		return false, err
	}
	if ptr.Deref(sourceDeployment.Spec.Replicas, 1) > 0 && ptr.Deref(destinationDeployment.Spec.Replicas, 1) == 0 {
		// The source's servers wait for their first mode, and the destination
		// has no server to be live.
		return false, nil
	}
	return false, needsOperator("no server of the source Deployment %s is ready and none of the destination's takes writes, so there is nothing to move from. "+
		"If no move from it finished, scale it up and run the cutover again; if one did, go back with a StorageMigration the other way", sourceDeployment.Name)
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
// revisions, and going back is a move the other way, unless the source's
// revision passed the floor in Drain, as goingBack says.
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
	case !goingBack(m) && (meta.IsStatusConditionTrue(m.Status.Conditions, string(infrav1alpha1.PhaseSwitch)) || (moved && (aborted == nil || aborted.Reason == reasonTooLate))):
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
	if goingBack(m) {
		reason, message = reasonFloorPassed, "The source's revision reached the floor while its servers stopped, so the move went back to the source. "+message
	} else if !m.Spec.Abort {
		switch r.timedOut(m) {
		case infrav1alpha1.PhaseCopy:
			reason, message = "CopyTimedOut", fmt.Sprintf("The copy didn't finish within %s. %s", m.Spec.CopyTimeout.Duration, message)
		case infrav1alpha1.PhaseReadOnly:
			reason, message = "ReadOnlyTimedOut", fmt.Sprintf("The source's servers didn't stop writes within %s. %s", m.Spec.StartTimeout.Duration, message)
		case infrav1alpha1.PhaseStart:
			reason, message = "StartTimedOut", fmt.Sprintf("The destination's servers weren't ready within %s. %s", m.Spec.StartTimeout.Duration, message)
		case infrav1alpha1.PhaseSwitch:
			reason, message = "SwitchTimedOut", fmt.Sprintf("The destination's servers weren't ready for the Lease handoff within %s after the watch hold. %s", m.Spec.StartTimeout.Duration, message)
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
	if meta.IsStatusConditionTrue(m.Status.Conditions, infrav1alpha1.ConditionServicesMoved) {
		return true, nil
	}
	// A Service or Deployment that is gone points nothing at the destination.
	destination := &appsv1.Deployment{}
	if err := r.Reader.Get(ctx, deploymentKey(m, m.Spec.Destination), destination); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	for _, ref := range m.Spec.ServiceRefs {
		svc := &corev1.Service{}
		if err := r.Reader.Get(ctx, types.NamespacedName{Namespace: m.Namespace, Name: ref.Name}, svc); apierrors.IsNotFound(err) {
			continue
		} else if err != nil {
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

// timedOut returns the phase holding writes before Leases move that has run
// longer than the spec allows, or "" if none has. ReadOnly and Switch wait on
// servers as Start does, so StartTimeout bounds them too, and Switch's begins
// after the watch hold it always contains. Once Leases moved, the Lease
// handoff's deadline bounds Switch instead.
func (r *StorageMigrationReconciler) timedOut(m *infrav1alpha1.StorageMigration) infrav1alpha1.StorageMigrationPhase {
	start := m.Spec.StartTimeout.Duration
	switchTimeout := r.SourceWatchHold + start
	if meta.IsStatusConditionTrue(m.Status.Conditions, infrav1alpha1.ConditionLeasesMoved) {
		switchTimeout = 0
	}
	for _, p := range []struct {
		phase   infrav1alpha1.StorageMigrationPhase
		timeout time.Duration
	}{
		{infrav1alpha1.PhaseReadOnly, start},
		{infrav1alpha1.PhaseCopy, m.Spec.CopyTimeout.Duration},
		{infrav1alpha1.PhaseStart, start},
		{infrav1alpha1.PhaseSwitch, switchTimeout},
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
	leasesMoved := meta.IsStatusConditionTrue(m.Status.Conditions, infrav1alpha1.ConditionLeasesMoved)
	if !leasesMoved {
		// Only the source took Lease writes, and Services point at the
		// destination only once Leases moved, so the source takes writes back
		// first, whatever later steps run into.
		if err := r.updateStatus(ctx, key, func(m *infrav1alpha1.StorageMigration) {
			m.Status.SourceMode, m.Status.DestinationMode = infrav1alpha1.StorageModeReadWrite, infrav1alpha1.StorageModeReadOnly
		}); err != nil {
			return 0, err
		}
	}
	// Before Start, the move changed no Service or Deployment, which may not
	// even be the right ones.
	if meta.FindStatusCondition(m.Status.Conditions, string(infrav1alpha1.PhaseStart)) == nil {
		return r.removeCopy(ctx, m)
	}
	source, destination, err := r.deployments(ctx, m)
	if err != nil {
		return 0, err
	}
	// Going back runs Switch and Drain the other way: the source's servers
	// start, Lease writes move back to them, then the Services, and the
	// destination's servers stop listening before the source takes writes.
	back := goingBack(m)
	if back {
		// The source's servers start before the destination stops Lease
		// writes, so leaders can't renew only while Lease writes move back. No
		// Service selects them, so no client reads them until then.
		if wait, err := r.startSource(ctx, m, source); err != nil || wait > 0 {
			return wait, err
		}
	}
	// Switch may have moved Lease writes and some Services to the destination.
	// The destination stops taking Lease writes before the source takes them
	// again.
	if err := r.updateStatus(ctx, key, func(m *infrav1alpha1.StorageMigration) {
		m.Status.DestinationMode = infrav1alpha1.StorageModeReadOnly
	}); err != nil {
		return 0, err
	}
	if !back {
		if err := r.selectServers(ctx, m, source, "Pointing the Service back at the source servers"); err != nil {
			return 0, err
		}
	}
	// Before Leases moved, the destination's servers never took a write, so
	// the abort doesn't wait on them, which a server that never starts could
	// hold up for good.
	// Once the source takes writes again, its Leases are newer than the
	// destination's, so the sync back runs only before.
	if leasesMoved && m.Status.SourceMode != infrav1alpha1.StorageModeReadWrite && (!back || m.Status.SourceMode == infrav1alpha1.StorageModeReadOnly) {
		wait, err := r.waitForServers(ctx, m, deploymentKey(m, m.Spec.Destination), 0, leaseWritesStopped)
		if err != nil || wait > 0 {
			if r.destinationStopping.IsZero() {
				r.destinationStopping = time.Now()
			}
			if time.Since(r.destinationStopping) < destinationStopWait {
				klog.InfoS("Waiting for the destination's servers to stop Lease writes", "err", err)
				return r.ServerPoll, nil
			}
			// A server that doesn't say it stopped taking Lease writes, whether
			// its metrics don't answer or it doesn't follow its mode, stops for
			// good once it exits, though leaders can't renew until then.
			klog.InfoS("Stopping the destination's servers, since one doesn't say it stopped Lease writes", "err", err)
			// Scaling down first would start their graceful stop, which a
			// shorter grace doesn't cut short.
			if err := r.killServers(ctx, destination); err != nil {
				return 0, err
			}
			if err := r.scale(ctx, destination, 0); err != nil {
				return 0, err
			}
			if left, err := r.serversLeft(ctx, destination); err != nil || left > 0 {
				return r.ServerPoll, err
			}
		}
		if err := r.checkStorages(ctx, m); err != nil {
			return 0, err
		}
		if back {
			// Clients that read the destination hold its revisions, so the
			// source's go past them before any client reads the source again.
			if err := r.Stores.PassDestination(ctx); err != nil {
				return 0, err
			}
		}
		if err := r.Stores.SyncLeasesToSource(ctx); err != nil {
			return 0, err
		}
		if back {
			return r.ServerPoll, r.updateStatus(ctx, key, func(m *infrav1alpha1.StorageMigration) {
				m.Status.SourceMode = infrav1alpha1.StorageModeReadOnlyExceptLeases
			})
		}
	}
	if back && m.Status.SourceMode == infrav1alpha1.StorageModeReadOnlyExceptLeases {
		if wait, err := r.drainDestination(ctx, m, source, destination); err != nil || wait > 0 {
			return wait, err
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
	return r.removeCopy(ctx, m)
}

// removeCopy removes the destination's copy once the source's servers take
// writes again, if Copy started one.
func (r *StorageMigrationReconciler) removeCopy(ctx context.Context, m *infrav1alpha1.StorageMigration) (time.Duration, error) {
	if meta.FindStatusCondition(m.Status.Conditions, string(infrav1alpha1.PhaseReadOnly)) == nil {
		return 0, nil
	}
	if wait, err := r.waitForServers(ctx, m, deploymentKey(m, m.Spec.Source), 1, readWrite); err != nil || wait > 0 {
		return wait, err
	}
	if meta.FindStatusCondition(m.Status.Conditions, string(infrav1alpha1.PhaseCopy)) == nil {
		return 0, nil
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
	// Setting the starting modes counts as a change, so a status without one
	// lost it to a CRD that prunes the field, and servers' answers to earlier
	// changes would pass for answers to the latest.
	if m.Status.ModeChange == 0 {
		key := client.ObjectKeyFromObject(m)
		if err := r.updateStatus(ctx, key, func(m *infrav1alpha1.StorageMigration) { m.Status.ModeChange = max(m.Status.ModeChange, 1) }); err != nil {
			return "", err
		}
		latest, err := r.get(ctx, key)
		if err != nil {
			return "", err
		}
		if latest.Status.ModeChange == 0 {
			return "", needsOperator("the StorageMigration's status lost modeChange, which an older CRD on the hosting cluster prunes; apply this release's StorageMigration CRD, then retry Preflight")
		}
	}
	if err := r.checkAccess(ctx, m); err != nil {
		return "", err
	}
	states, err := r.states(ctx, m, deploymentKey(m, m.Spec.Source), r.Servers.States)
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
	found, err := r.Stores.Preflight(ctx, m.Spec.RevisionBuffer)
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
// the first source server, loaded the same encryption config, and serves the
// storage the move names for its side. Servers with the same encryption config
// read every object the other side's encrypted, so the move needn't decrypt
// any.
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
			case s.EncryptionConfig == "":
				return needsOperator("server %s doesn't report its encryption config; it runs a version older than the move needs", s.Name)
			case s.EncryptionConfig == storagemode.EncryptionConfigReloads:
				return needsOperator("server %s reloads its encryption config automatically, so the move can't tell which config it uses. "+
					"Turn off --encryption-provider-config-automatic-reload on both Deployments for the move", s.Name)
			case s.EncryptionConfig != sources[0].EncryptionConfig:
				return needsOperator("server %s has encryption config %s, and source server %s has %s, so one can't read what the other encrypts. Give both Deployments the same --encryption-provider-config file",
					s.Name, s.EncryptionConfig, sources[0].Name, sources[0].EncryptionConfig)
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
	// The condition records that the source may be read-only, so an abort
	// waits for its servers to take writes again.
	if err := r.updateStatus(ctx, key, func(m *infrav1alpha1.StorageMigration) {
		m.Status.SourceMode = infrav1alpha1.StorageModeReadOnlyExceptLeases
		m.Status.DestinationMode = infrav1alpha1.StorageModeReadOnly
		if meta.FindStatusCondition(m.Status.Conditions, string(infrav1alpha1.PhaseReadOnly)) == nil {
			meta.SetStatusCondition(&m.Status.Conditions, metav1.Condition{
				Type: string(infrav1alpha1.PhaseReadOnly), Status: metav1.ConditionUnknown, Reason: "Stopping",
				Message: "Waiting for the source's servers to stop writes other than to Leases", ObservedGeneration: m.Generation,
			})
		}
	}); err != nil {
		return 0, err
	}
	if wait, err := r.waitForServers(ctx, m, deploymentKey(m, m.Spec.Source), 1, writesStopped); err != nil || wait > 0 {
		return wait, err
	}
	if m.Status.Revision != 0 {
		return 0, nil
	}
	rev, err := r.Stores.SourceRevision(ctx, LeaseCut{})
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
	return r.waitFor(ctx, m, deployment, want, ready, r.Servers.States)
}

// waitForReadyServers is waitForServers for the Deployment's ready servers
// only, the ones Services route to. A server shutting down stops being ready,
// so it doesn't hold up a wait for servers to take requests.
func (r *StorageMigrationReconciler) waitForReadyServers(ctx context.Context, m *infrav1alpha1.StorageMigration, deployment types.NamespacedName,
	want int, ready func(ServerState) bool) (time.Duration, error) {
	return r.waitFor(ctx, m, deployment, want, ready, r.Servers.ReadyStates)
}

func (r *StorageMigrationReconciler) waitFor(ctx context.Context, m *infrav1alpha1.StorageMigration, deployment types.NamespacedName,
	want int, ready func(ServerState) bool, read func(context.Context, types.NamespacedName) ([]ServerState, error)) (time.Duration, error) {
	states, err := r.states(ctx, m, deployment, read)
	if err != nil {
		return 0, err
	}
	change, err := r.modeChange(ctx, m)
	if err != nil {
		return 0, err
	}
	if len(states) < want || slices.ContainsFunc(states, func(s ServerState) bool { return s.ModeChange < change || !ready(s) }) {
		klog.V(2).InfoS("Waiting for the servers", "deployment", deployment, "want", want, "modeChange", change, "servers", states)
		return r.ServerPoll, nil
	}
	return 0, nil
}

// modeChange returns the count of the latest change to the modes. A server
// that reports an earlier count answers an earlier change: one slow to follow
// the status can report Lease writes stopped by a change since undone.
func (r *StorageMigrationReconciler) modeChange(ctx context.Context, m *infrav1alpha1.StorageMigration) (int64, error) {
	latest, err := r.get(ctx, client.ObjectKeyFromObject(m))
	if err != nil {
		return 0, err
	}
	return max(latest.Status.ModeChange, m.Status.ModeChange), nil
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
func (r *StorageMigrationReconciler) states(ctx context.Context, m *infrav1alpha1.StorageMigration, deployment types.NamespacedName,
	read func(context.Context, types.NamespacedName) ([]ServerState, error)) ([]ServerState, error) {
	states, err := read(ctx, deployment)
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
	sources, err := r.states(ctx, m, client.ObjectKeyFromObject(source), r.Servers.States)
	if err != nil {
		return 0, err
	}
	destinations, err := r.states(ctx, m, client.ObjectKeyFromObject(destination), r.Servers.States)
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
	if c := meta.FindStatusCondition(m.Status.Conditions, string(infrav1alpha1.PhaseSwitch)); c == nil || c.Status != metav1.ConditionUnknown {
		if err := r.setCondition(ctx, key, string(infrav1alpha1.PhaseSwitch), metav1.ConditionUnknown,
			"Waiting", "Waiting to hand Lease writes and the Services to the destination's servers"); err != nil {
			return 0, err
		}
	}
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
	// The destination's servers were ready at Start, but Switch can come much
	// later. Once Leases move, only they take Lease writes, so they all have
	// to be ready first.
	leasesMoved := meta.IsStatusConditionTrue(m.Status.Conditions, infrav1alpha1.ConditionLeasesMoved)
	handingOver := !leasesMoved && m.Status.SourceMode == infrav1alpha1.StorageModeReadOnly
	servicesMoved := meta.IsStatusConditionTrue(m.Status.Conditions, infrav1alpha1.ConditionServicesMoved)
	// Once Leases moved, committing the switch ends the freeze sooner than an
	// abort, which copies every Lease back, so Switch commits whenever it can
	// and fails only once it would wait past the handoff's deadline.
	untilDeadline := func(wait time.Duration, err error) (time.Duration, error) {
		if !leasesMoved || servicesMoved {
			return wait, err
		}
		left := time.Until(handoffDeadline(m))
		if left <= 0 {
			const late = "the destination's servers didn't take Lease writes by the Lease handoff's deadline, so the Services can't move"
			if err != nil {
				return 0, needsOperator("%s: %v", late, err)
			}
			return 0, needsOperator(late)
		}
		return min(wait, left), err
	}
	want := m.Status.SourceReplicas
	if leasesMoved || handingOver {
		// No side takes Lease renewals until the handoff ends, and the
		// Services list only ready servers, so one is enough to go on.
		want = 1
	}
	if st := destination.Status; st.ObservedGeneration < destination.Generation || st.ReadyReplicas < want {
		klog.V(2).InfoS("Waiting for the destination servers to be ready", "deployment", destination.Name, "ready", st.ReadyReplicas, "want", want)
		if handingOver {
			return r.ServerPoll, r.giveLeaseWritesBack(ctx, key, r.handoffChange(m), errors.New("no destination server is ready"))
		}
		return untilDeadline(r.ServerPoll, nil)
	}
	// The source's Leases are final once it stops taking Lease writes, and the
	// destination's are as the copy left them. Syncing again once the
	// destination takes Lease writes would undo those.
	if !leasesMoved {
		if wait, err := r.handOverLeases(ctx, m); err != nil || wait > 0 {
			return wait, err
		}
		if m, err = r.get(ctx, key); err != nil {
			return 0, err
		}
		leasesMoved = true
	} else if err := r.updateStatus(ctx, key, func(m *infrav1alpha1.StorageMigration) {
		m.Status.SourceMode = infrav1alpha1.StorageModeReadOnly
	}); err != nil {
		return 0, err
	}
	// The Services route only to ready servers, so a server that went away or
	// stopped being ready doesn't hold up renewals on the others.
	ready, err := r.Servers.ReadyStates(ctx, deploymentKey(m, m.Spec.Destination))
	if err != nil {
		return untilDeadline(0, err)
	}
	change, err := r.modeChange(ctx, m)
	if err != nil {
		return untilDeadline(0, err)
	}
	if len(ready) == 0 || slices.ContainsFunc(ready, func(s ServerState) bool { return s.ModeChange < change || !leaseWrites(s) }) {
		klog.V(2).InfoS("Waiting for the ready destination servers to take Lease writes", "deployment", destination.Name, "servers", ready)
		return untilDeadline(r.ServerPoll, nil)
	}
	if !servicesMoved {
		// Past this, the move can't go back, so the source's revision has to
		// leave room for the rest of the move, which a destination slow to be
		// ready could have used up, and an abort requested meanwhile comes
		// first.
		var cut LeaseCut
		if r.handoff != nil {
			cut = r.handoff.cut
		}
		if err := r.checkHeadroom(ctx, m, cut); err != nil {
			return 0, err
		}
		abort := false
		if err := r.updateStatus(ctx, key, func(m *infrav1alpha1.StorageMigration) {
			if abort = m.Spec.Abort; !abort {
				meta.SetStatusCondition(&m.Status.Conditions, metav1.Condition{
					Type: infrav1alpha1.ConditionServicesMoved, Status: metav1.ConditionTrue, Reason: "Moving",
					Message: "Services point at the destination's servers, so clients may have seen its revisions", ObservedGeneration: m.Generation,
				})
			}
		}); err != nil {
			return 0, err
		}
		if abort {
			return next.RequeueAfter, nil
		}
	}
	r.handoff = nil
	return 0, r.selectServers(ctx, m, destination, "Pointing the Service at the destination servers")
}

// handOverLeases syncs the source's Leases to the destination while their
// holders still renew them, stops the source's Lease writes, writes to the
// destination what changed since, and lets the destination take Lease writes.
// No leader can renew in between, so it checks the floor before it starts,
// and on any failure, or once the handoff takes longer than its Leases' holders
// allow, gives the source its Lease writes back, so leaders keep their Leases
// while an operator looks.
func (r *StorageMigrationReconciler) handOverLeases(ctx context.Context, m *infrav1alpha1.StorageMigration) (time.Duration, error) {
	key := client.ObjectKeyFromObject(m)
	if m.Status.SourceMode == infrav1alpha1.StorageModeReadOnly && r.handoff == nil {
		return next.RequeueAfter, r.giveLeaseWritesBack(ctx, key, m.Status.ModeChange, errors.New("no Lease handoff is under way in this cutover"))
	}
	if m.Status.SourceMode != infrav1alpha1.StorageModeReadOnly {
		if wait, err := r.waitForRenewals(ctx, m); err != nil || wait > 0 {
			return wait, err
		}
		if _, err := r.checkFloor(ctx, m, LeaseCut{}); err != nil {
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
		before, read := m.Status.ModeChange, time.Now()
		cut, err := r.Stores.PresyncLeases(ctx)
		if err != nil {
			return 0, err
		}
		budget := handoffBudget(cut.leases, read)
		if budget <= 2*r.ServerPoll {
			return 0, needsOperator("the Leases' holders allow %s without a renewal, too short to stop the source's Lease writes and see them stopped, which takes over two server polls of %s",
				budget, r.ServerPoll)
		}
		deadline := metav1.NewMicroTime(time.Now().Add(budget))
		ours := false
		stopped, err := r.updateStatusTo(ctx, key, func(m *infrav1alpha1.StorageMigration) {
			// Another cutover may have changed the modes since the presync.
			if ours = m.Status.ModeChange == before && m.Status.SourceMode != infrav1alpha1.StorageModeReadOnly; !ours {
				return
			}
			m.Status.SourceMode = infrav1alpha1.StorageModeReadOnly
			m.Status.LeaseHandoffDeadline = &deadline
			meta.SetStatusCondition(&m.Status.Conditions, metav1.Condition{
				Type: infrav1alpha1.ConditionLeasesMoved, Status: metav1.ConditionUnknown, Reason: "HandingOver",
				Message: "Neither side takes Lease writes until the destination holds the source's Leases", ObservedGeneration: m.Generation,
			})
		})
		if err != nil {
			return 0, err
		}
		if !ours {
			return 0, r.superseded(before)
		}
		if stopped.Status.LeaseHandoffDeadline == nil {
			err := needsOperator("the StorageMigration's status lost leaseHandoffDeadline, which an older CRD on the hosting cluster prunes; apply this release's StorageMigration CRD, then retry Switch")
			return 0, r.endHandoff(ctx, key, stopped.Status.ModeChange, err)
		}
		r.handoff = &leaseHandoff{cut: cut, budget: budget, stop: stopped.Status.ModeChange}
		m = stopped
	}
	h, deadline := r.handoff, handoffDeadline(m)
	handoff, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	wait, err := r.syncLeases(handoff, m, h)
	if err == nil && wait > 0 && !time.Now().Before(deadline) {
		err = context.DeadlineExceeded
	}
	if err != nil {
		// The handoff's context may have run out. The reconcile's own runs
		// out once this cutover stops leading, and then the next leader gives
		// the Lease writes back.
		switch {
		case errors.Is(err, errNoLongerLeads):
			return 0, err
		case errors.Is(err, errCutGone):
			return next.RequeueAfter, r.giveLeaseWritesBack(ctx, key, h.stop, err)
		}
		if handoff.Err() != nil || errors.Is(err, context.DeadlineExceeded) {
			err = needsOperator("the Lease handoff didn't finish within %s, a third of the shortest duration of a held Lease: %v", h.budget, err)
		}
		return 0, r.endHandoff(ctx, key, h.stop, err)
	}
	if wait > 0 {
		return min(wait, time.Until(deadline)), nil
	}
	return 0, nil
}

// handoffDeadline returns when the Lease handoff in m's status stops waiting,
// or the zero time, long past, when it records none.
func handoffDeadline(m *infrav1alpha1.StorageMigration) time.Time {
	if m.Status.LeaseHandoffDeadline == nil {
		return time.Time{}
	}
	return m.Status.LeaseHandoffDeadline.Time
}

// handoffChange returns the mode change that stopped the source's Lease
// writes for this cutover's handoff, or, with none under way here, m's latest.
func (r *StorageMigrationReconciler) handoffChange(m *infrav1alpha1.StorageMigration) int64 {
	if r.handoff != nil {
		return r.handoff.stop
	}
	return m.Status.ModeChange
}

// leaseRetryPeriod is how often client-go leader election usually tries to
// renew a Lease.
const leaseRetryPeriod = 2 * time.Second

// waitForRenewals returns how long to wait before a handoff: until every
// source server takes Lease writes, and after one gave them back, a retry
// period more, so leaders renew before the next freeze.
func (r *StorageMigrationReconciler) waitForRenewals(ctx context.Context, m *infrav1alpha1.StorageMigration) (time.Duration, error) {
	// A cutover that restarted after a give-back doesn't know of it, so every
	// handoff waits for the source's servers to take Lease writes.
	if wait, err := r.waitForServers(ctx, m, deploymentKey(m, m.Spec.Source), 0, leaseWrites); err != nil || wait > 0 {
		return wait, err
	}
	if !r.leaseWritesBack {
		return 0, nil
	}
	if r.renewalsFrom.IsZero() {
		r.renewalsFrom = time.Now()
	}
	if wait := time.Until(r.renewalsFrom.Add(leaseRetryPeriod)); wait > 0 {
		return wait, nil
	}
	r.leaseWritesBack, r.renewalsFrom = false, time.Time{}
	return 0, nil
}

// leaseHandoff is a Lease handoff under way in this cutover: what the
// presync left the destination holding, how long the handoff may take, and
// the mode change that stopped the source's Lease writes for it.
type leaseHandoff struct {
	cut    LeaseCut
	budget time.Duration
	stop   int64
}

// giveLeaseWritesBack lets the source's servers take Lease writes again, if
// the modes are still those of mode change stop: a handoff another cutover
// started since, or one the destination took over, keeps them. The status
// write that records the handoff can land even when its response fails.
func (r *StorageMigrationReconciler) giveLeaseWritesBack(ctx context.Context, key types.NamespacedName, stop int64, why error) error {
	_, err := r.returnLeaseWrites(ctx, key, stop, why)
	return err
}

// returnLeaseWrites is giveLeaseWritesBack, reporting whether another
// cutover changed the modes since mode change stop: this one writes only the
// commit, mode change stop+1, before giving the writes back, and another
// gives them back or stops them before it commits.
func (r *StorageMigrationReconciler) returnLeaseWrites(ctx context.Context, key types.NamespacedName, stop int64, why error) (superseded bool, err error) {
	r.handoff = nil
	err = r.updateStatus(ctx, key, func(m *infrav1alpha1.StorageMigration) {
		moved := meta.IsStatusConditionTrue(m.Status.Conditions, infrav1alpha1.ConditionLeasesMoved)
		superseded = m.Status.ModeChange != stop && (m.Status.ModeChange != stop+1 || !moved)
		if m.Status.ModeChange != stop || moved {
			klog.InfoS("Leaving the Lease writes as they are, since the modes changed", "storageMigration", key, "modeChange", m.Status.ModeChange, "expected", stop)
			return
		}
		klog.InfoS("Giving the source's servers their Lease writes back", "storageMigration", key, "err", why)
		m.Status.SourceMode = infrav1alpha1.StorageModeReadOnlyExceptLeases
		m.Status.LeaseHandoffDeadline = nil
		meta.RemoveStatusCondition(&m.Status.Conditions, infrav1alpha1.ConditionLeasesMoved)
		r.leaseWritesBack, r.renewalsFrom = true, time.Time{}
	})
	return superseded, err
}

// endHandoff gives the source its Lease writes back after err ended the
// handoff that this cutover's mode change stop began. A superseded cutover
// exits instead, so err can't fail the move.
func (r *StorageMigrationReconciler) endHandoff(ctx context.Context, key types.NamespacedName, stop int64, err error) error {
	superseded, back := r.returnLeaseWrites(ctx, key, stop, err)
	if back == nil && superseded {
		return r.superseded(stop)
	}
	return errors.Join(err, back)
}

// syncLeases waits until the source's servers take no Lease write, writes to
// the destination what changed in their Leases since cut, and lets the
// destination take Lease writes.
func (r *StorageMigrationReconciler) syncLeases(ctx context.Context, m *infrav1alpha1.StorageMigration, h *leaseHandoff) (time.Duration, error) {
	cut := h.cut
	if wait, err := r.waitForServers(ctx, m, deploymentKey(m, m.Spec.Source), 0, leaseWritesStopped); err != nil || wait > 0 {
		return wait, err
	}
	// The source's revision is final but for other writers to its storage,
	// and the move can still abort, which it can't once the destination
	// issues revisions from the floor.
	if _, err := r.checkFloor(ctx, m, cut); err != nil {
		return 0, err
	}
	latest, err := r.get(ctx, client.ObjectKeyFromObject(m))
	if err != nil {
		return 0, err
	}
	if latest.Status.ModeChange != h.stop || latest.Status.SourceMode != infrav1alpha1.StorageModeReadOnly {
		return 0, r.superseded(h.stop)
	}
	if err := r.Stores.SyncLeaseChanges(ctx, cut); err != nil {
		return 0, err
	}
	// Another cutover may have given the source its Lease writes back, or
	// started a handoff of its own, since this one stopped them.
	ours := false
	if err := r.updateStatus(ctx, client.ObjectKeyFromObject(m), func(m *infrav1alpha1.StorageMigration) {
		ours = m.Status.ModeChange == h.stop && m.Status.SourceMode == infrav1alpha1.StorageModeReadOnly
		if !ours {
			return
		}
		m.Status.DestinationMode = infrav1alpha1.StorageModeReadOnlyExceptLeases
		meta.SetStatusCondition(&m.Status.Conditions, metav1.Condition{
			Type: infrav1alpha1.ConditionLeasesMoved, Status: metav1.ConditionTrue, Reason: "Synced",
			Message: "The destination holds the source's Leases and takes Lease writes", ObservedGeneration: m.Generation,
		})
	}); err != nil {
		return 0, err
	}
	if !ours {
		return 0, r.superseded(h.stop)
	}
	return 0, nil
}

// superseded ends this cutover once another changed the modes since mode
// change seen, during a handoff only one cutover may run: only the cutover
// writes the modes, so this one no longer leads.
func (r *StorageMigrationReconciler) superseded(seen int64) error {
	r.handoff = nil
	err := fmt.Errorf("another cutover changed the storage modes since mode change %d, so %w", seen, errNoLongerLeads)
	if r.Stop != nil {
		r.Stop(err)
	}
	return reconcile.TerminalError(err)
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
	source, destination, err := r.deployments(ctx, m)
	if err != nil {
		return 0, err
	}
	// The Services route to the destination's servers once their
	// EndpointSlices catch up, and only then can the source's clients
	// reconnect.
	if missing, err := r.servicesWithoutEndpoints(ctx, m, destination); err != nil || len(missing) > 0 {
		klog.V(2).InfoS("Waiting for the Services to route to the destination's servers", "services", missing)
		return r.ServerPoll, err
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
	// No client learns the source's revision after its last server stops,
	// so the floor is checked now, and later writes to a shared etcd can't
	// fail the move. The servers' open watches can still carry newer
	// revisions until they exit, but Switch left half the revision buffer,
	// about 12 minutes of the source's writes at the rate Preflight measured.
	if _, err := r.checkFloor(ctx, m, LeaseCut{}); errors.Is(err, errNeedsOperator) {
		return 0, fmt.Errorf("%w: %w", errFloorPassed, err)
	} else if err != nil {
		return 0, err
	}
	return 0, nil
}

// errFloorPassed marks a Drain whose source reached the floor while its
// servers stopped, which retrying can't undo, as the revision only grows.
var errFloorPassed = errors.New("the move goes back to the source")

// reasonFloorPassed is the reason of a Drain, and then of the abort, whose
// source reached the floor.
const reasonFloorPassed = "FloorPassed"

// goingBack reports whether Drain found the source past the floor. Before
// AllowWrites, the destination gave out only the floor and its Lease writes'
// revisions, which the source's revision can be raised past, so going back
// can't show a client revisions going back, and the move goes back to the
// source rather than hold writes for good.
func goingBack(m *infrav1alpha1.StorageMigration) bool {
	c := meta.FindStatusCondition(m.Status.Conditions, string(infrav1alpha1.PhaseDrain))
	return c != nil && c.Status == metav1.ConditionFalse && c.Reason == reasonFloorPassed &&
		meta.FindStatusCondition(m.Status.Conditions, string(infrav1alpha1.PhaseAllowWrites)) == nil
}

// startSource scales the source back to the servers it had, and waits until
// they're ready.
func (r *StorageMigrationReconciler) startSource(ctx context.Context, m *infrav1alpha1.StorageMigration, source *appsv1.Deployment) (time.Duration, error) {
	replicas := m.Status.SourceReplicas
	if err := r.scale(ctx, source, replicas); err != nil {
		return 0, err
	}
	if st := source.Status; st.ObservedGeneration < source.Generation || st.ReadyReplicas < replicas {
		klog.InfoS("Waiting for the source servers to be ready", "deployment", source.Name, "ready", st.ReadyReplicas, "want", replicas)
		return r.ServerPoll, nil
	}
	return 0, nil
}

// drainDestination moves the Services back to the source once each of its
// servers takes Lease writes, and stops the destination's servers once the
// Services route to the source. Until none listens, a client on one could
// read writes the source takes as missing, so the source takes them only
// after.
func (r *StorageMigrationReconciler) drainDestination(ctx context.Context, m *infrav1alpha1.StorageMigration, source, destination *appsv1.Deployment) (time.Duration, error) {
	if wait, err := r.waitForReadyServers(ctx, m, deploymentKey(m, m.Spec.Source), int(m.Status.SourceReplicas), leaseWrites); err != nil || wait > 0 {
		return wait, err
	}
	if err := r.selectServers(ctx, m, source, "Pointing the Service back at the source servers"); err != nil {
		return 0, err
	}
	if missing, err := r.servicesWithoutEndpoints(ctx, m, source); err != nil || len(missing) > 0 {
		klog.V(2).InfoS("Waiting for the Services to route to the source's servers", "services", missing)
		return r.ServerPoll, err
	}
	if err := r.scale(ctx, destination, 0); err != nil {
		return 0, err
	}
	listening, err := r.Servers.Listening(ctx, deploymentKey(m, m.Spec.Destination))
	if err != nil || len(listening) > 0 {
		klog.V(2).InfoS("Waiting for the destination's servers to stop listening", "servers", listening)
		return r.ServerPoll, err
	}
	return 0, nil
}

// servicesWithoutEndpoints returns the listed Services whose EndpointSlices
// list no ready endpoint on one of d's pods.
func (r *StorageMigrationReconciler) servicesWithoutEndpoints(ctx context.Context, m *infrav1alpha1.StorageMigration, d *appsv1.Deployment) ([]string, error) {
	pods := &corev1.PodList{}
	if err := r.Reader.List(ctx, pods, client.InNamespace(m.Namespace), client.MatchingLabels(d.Spec.Selector.MatchLabels)); err != nil {
		return nil, err
	}
	ours := map[string]bool{}
	for _, pod := range pods.Items {
		ours[pod.Name] = true
	}
	var missing []string
	for _, ref := range m.Spec.ServiceRefs {
		slices := &discoveryv1.EndpointSliceList{}
		if err := r.Reader.List(ctx, slices, client.InNamespace(m.Namespace), client.MatchingLabels{discoveryv1.LabelServiceName: ref.Name}); err != nil {
			return nil, err
		}
		if !routesTo(slices.Items, ours) {
			missing = append(missing, ref.Name)
		}
	}
	return missing, nil
}

// routesTo reports whether slices list a ready endpoint on one of pods.
func routesTo(slices []discoveryv1.EndpointSlice, pods map[string]bool) bool {
	for _, slice := range slices {
		for _, e := range slice.Endpoints {
			if e.Conditions.Ready != nil && *e.Conditions.Ready && e.TargetRef != nil && e.TargetRef.Kind == "Pod" && pods[e.TargetRef.Name] {
				return true
			}
		}
	}
	return false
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

// killServers deletes d's pods with a second's grace, so one that can't act on
// SIGTERM, such as a frozen one, exits without waiting out its grace period.
// No Service selects them while it's called.
func (r *StorageMigrationReconciler) killServers(ctx context.Context, d *appsv1.Deployment) error {
	pods := &corev1.PodList{}
	if err := r.Reader.List(ctx, pods, client.InNamespace(d.Namespace), client.MatchingLabels(d.Spec.Selector.MatchLabels)); err != nil {
		return err
	}
	for _, pod := range pods.Items {
		if terminated(&pod) {
			continue
		}
		if err := r.Client.Delete(ctx, &pod, client.GracePeriodSeconds(1)); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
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

// check confirms both storages still hold the same objects, so nothing wrote
// to either since the copy.
func (r *StorageMigrationReconciler) check(ctx context.Context, m *infrav1alpha1.StorageMigration) error {
	if err := r.checkSwitched(ctx, m, true); err != nil {
		return err
	}
	rev, err := r.Stores.SourceRevision(ctx, LeaseCut{})
	if err != nil {
		return err
	}
	_, err = r.compare(ctx, rev)
	return err
}

// checkFloor returns the source's revision, and fails once it reaches the
// floor, where a client could hold a revision the destination also issues.
func (r *StorageMigrationReconciler) checkFloor(ctx context.Context, m *infrav1alpha1.StorageMigration, cut LeaseCut) (int64, error) {
	rev, err := r.Stores.SourceRevision(ctx, cut)
	if err != nil {
		return 0, err
	}
	if rev >= m.Status.RevisionFloor {
		return 0, needsOperator("the source's revision %d reached the floor %d", rev, m.Status.RevisionFloor)
	}
	return rev, nil
}

// destinationStopWait is how long an abort after the Lease handoff waits for
// the destination's servers to say they stopped Lease writes before it stops
// the servers instead: a third of the usual Lease duration, since leaders
// can't renew meanwhile, while stopping the servers takes their whole grace.
const destinationStopWait = defaultLeaseDuration / 3

// checkHeadroom fails unless the source's revision is at least half the
// revision buffer below the floor. Preflight sized the buffer at twice how far
// the revision moves over the whole move, so a move that kept to its
// timeouts and the measured rate has that much left for the source's servers
// to serve until they stop.
func (r *StorageMigrationReconciler) checkHeadroom(ctx context.Context, m *infrav1alpha1.StorageMigration, cut LeaseCut) error {
	rev, err := r.checkFloor(ctx, m, cut)
	if err != nil {
		return err
	}
	if left := m.Status.RevisionFloor - rev; left < m.Spec.RevisionBuffer/2 {
		return needsOperator("the source's revision %d is %d below the floor %d, less than half of revisionBuffer %d, which the rest of the move may take",
			rev, left, m.Status.RevisionFloor, m.Spec.RevisionBuffer)
	}
	return nil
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
	_, err := r.updateStatusTo(ctx, key, change)
	return err
}

// updateStatusTo is updateStatus, returning the status it wrote.
func (r *StorageMigrationReconciler) updateStatusTo(ctx context.Context, key types.NamespacedName, change func(*infrav1alpha1.StorageMigration)) (*infrav1alpha1.StorageMigration, error) {
	var written *infrav1alpha1.StorageMigration
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		m, err := r.get(ctx, key)
		if err != nil {
			return err
		}
		source, destination := m.Status.SourceMode, m.Status.DestinationMode
		change(m)
		if m.Status.SourceMode != source || m.Status.DestinationMode != destination {
			m.Status.ModeChange++
		}
		written = m
		return r.Client.Status().Update(ctx, m)
	})
	return written, err
}

func (r *StorageMigrationReconciler) setCondition(ctx context.Context, key types.NamespacedName, condition string,
	status metav1.ConditionStatus, reason, message string) error {
	return r.updateStatus(ctx, key, func(m *infrav1alpha1.StorageMigration) {
		meta.SetStatusCondition(&m.Status.Conditions, metav1.Condition{
			Type: condition, Status: status, Reason: reason, Message: message, ObservedGeneration: m.Generation,
		})
	})
}
