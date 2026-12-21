// SPDX-License-Identifier: AGPL-3.0-only

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// StorageType is a storage the API server keeps its objects in.
// +kubebuilder:validation:Enum=Etcd;CockroachDB
type StorageType string

const (
	StorageTypeEtcd        StorageType = "Etcd"
	StorageTypeCockroachDB StorageType = "CockroachDB"
)

// StorageMode is whether API servers accept writes to their storage.
// +kubebuilder:validation:Enum=ReadWrite;ReadOnlyExceptLeases;ReadOnly
type StorageMode string

const (
	// StorageModeReadWrite accepts every write.
	StorageModeReadWrite StorageMode = "ReadWrite"
	// StorageModeReadOnlyExceptLeases rejects every write but those to
	// coordination.k8s.io Leases, so leader election keeps working while the
	// move holds writes. Only one side of a move is in it at a time.
	StorageModeReadOnlyExceptLeases StorageMode = "ReadOnlyExceptLeases"
	// StorageModeReadOnly rejects every write, the servers' own included.
	StorageModeReadOnly StorageMode = "ReadOnly"
)

// Valid reports whether m is one of the modes.
func (m StorageMode) Valid() bool {
	return m == StorageModeReadWrite || m == StorageModeReadOnlyExceptLeases || m == StorageModeReadOnly
}

// StorageMigrationSpec defines a move of the API server's objects from one
// storage to another.
// +kubebuilder:validation:XValidation:rule="self.source.type != self.destination.type",message="source and destination must be different storage types"
type StorageMigrationSpec struct {
	// Source is the storage the move starts from. The cutover and the servers
	// pick their side from it, so it can't change.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="source is immutable"
	Source StorageMigrationEndpoint `json:"source"`

	// Destination is the storage the move ends on. It can't change, as Source
	// can't.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="destination is immutable"
	Destination StorageMigrationEndpoint `json:"destination"`

	// ServiceRefs are the Services that route to the API servers. Start narrows
	// each to the source Deployment's labels before the destination's servers
	// start, and Switch moves each to the destination Deployment's labels.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="serviceRefs is immutable"
	// +listType=map
	// +listMapKey=name
	ServiceRefs []ObjectReference `json:"serviceRefs"`

	// RevisionBuffer is how far above the source's revision at the freeze the
	// destination's revisions start. It has to exceed how far the source's
	// revision can move until no server on the source is left, which Lease
	// writes keep moving until Switch. Preflight measures how fast the
	// source's revision moves, and refuses a buffer under twice as far as it
	// can move before the move's last source server stops.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="revisionBuffer is immutable"
	RevisionBuffer int64 `json:"revisionBuffer"`

	// StartTimeout is how long Start waits for the destination's servers to
	// be ready before the move aborts on its own, so servers that never start
	// don't hold writes. It bounds the other waits on servers while writes are
	// held the same way: ReadOnly's for the source's servers to stop writes,
	// and Switch's, after its watch hold, for the destination's servers until
	// Leases move. A Start that fails aborts the move at once. Preflight
	// refuses 0 or less, since the revision buffer has to cover the longest
	// of each.
	// +kubebuilder:default="5m"
	// +optional
	StartTimeout metav1.Duration `json:"startTimeout,omitempty"`

	// CopyTimeout is how long Copy may run before the move aborts on its own,
	// so a copy that keeps failing or never finishes doesn't hold writes. A
	// copy still under way when it runs out is canceled. A Copy that fails
	// aborts the move at once. Preflight refuses 0 or less, since the revision
	// buffer has to cover the longest Copy.
	// +kubebuilder:default="5m"
	// +optional
	CopyTimeout metav1.Duration `json:"copyTimeout,omitempty"`

	// Gates are phases the move doesn't start until they're removed.
	// +optional
	// +listType=set
	Gates []StorageMigrationPhase `json:"gates,omitempty"`

	// EtcdBackup is the etcd backup Preflight requires a recent copy of. An
	// operator runs it just before the move.
	// +optional
	EtcdBackup *StorageMigrationBackup `json:"etcdBackup,omitempty"`

	// Abort undoes a move whose Switch hasn't pointed a Service at the
	// destination: the source's servers go back to read-write, the
	// destination's stop, and the destination's copy is removed. From then
	// on, going back is a StorageMigration the other way. A move aborts on
	// its own, too, when ReadOnly, Copy, Start or Switch fails before a
	// Service points at the destination, since writes stay held until it
	// ends. Past Switch, it goes back to the source on its own only when
	// Drain finds the source's revision at the floor, with reason
	// FloorPassed: the source's revision is raised past every one the
	// destination gave out, and the destination's servers stop listening
	// before the source takes writes.
	// +optional
	Abort bool `json:"abort,omitempty"`
}

// StorageMigrationBackup is a CronJob whose Jobs back etcd up.
type StorageMigrationBackup struct {
	// Namespace is the CronJob's namespace.
	// +kubebuilder:validation:Required
	Namespace string `json:"namespace"`

	// CronJobName is the CronJob's name. A Job it owns, scheduled or created
	// from it by hand, counts once it completes.
	// +kubebuilder:validation:Required
	CronJobName string `json:"cronJobName"`

	// MaxAge is how long before Preflight such a Job may have completed.
	// +kubebuilder:validation:Required
	MaxAge metav1.Duration `json:"maxAge"`
}

// StorageMigrationPhase is a step of a move. Each has a condition of the same
// type, True once the phase is done.
// +kubebuilder:validation:Enum=Preflight;ReadOnly;Copy;Start;Switch;Drain;Check;AllowWrites;Finish
type StorageMigrationPhase string

const (
	// PhasePreflight checks what the move needs while writes still work: the
	// servers' version and etcd prefix, a recent backup, and both storages.
	PhasePreflight StorageMigrationPhase = "Preflight"
	// PhaseReadOnly makes the source servers read-only except for Leases, and
	// records the source's revision once no other write is under way.
	PhaseReadOnly StorageMigrationPhase = "ReadOnly"
	// PhaseCopy copies the source's objects at that revision and compares
	// the copy. Its condition is Unknown while it copies, since the time it
	// began, which CopyTimeout counts from.
	PhaseCopy StorageMigrationPhase = "Copy"
	// PhaseStart starts as many destination servers as the source has, and
	// waits until they are ready and read-only. Its condition is Unknown while
	// it waits, since the time it began, which StartTimeout counts from.
	PhaseStart StorageMigrationPhase = "Start"
	// PhaseSwitch waits until the source servers' watches have had a bookmark
	// since the freeze, moves Lease writes from the source servers to the
	// destination's, one side at a time, then points the Services at the
	// destination servers once they're all ready. Until Drain's source servers stop listening, a
	// client still connected to one can read Leases older than the
	// destination's.
	PhaseSwitch StorageMigrationPhase = "Switch"
	// PhaseDrain waits until every Service's EndpointSlices list a ready
	// destination server, then scales the source servers to none, so their
	// clients reconnect to the destination's, and waits until none takes a
	// new request. Their open watches drain after that, while writes go on.
	PhaseDrain StorageMigrationPhase = "Drain"
	// PhaseCheck confirms that nothing changed either storage since the copy.
	PhaseCheck StorageMigrationPhase = "Check"
	// PhaseAllowWrites makes the destination servers read-write.
	PhaseAllowWrites StorageMigrationPhase = "AllowWrites"
	// PhaseFinish waits for the source servers to exit, then removes what the
	// move left behind that would stop the next one, and marks the move done.
	// A move to CockroachDB removes the marker an earlier move back left in
	// etcd. A move back to etcd empties CockroachDB, so the next move can
	// import into it. Gate it to watch the destination's servers for a while
	// first, while CockroachDB still holds its objects. Remove
	// --storage-migration from both Deployments before deleting the move,
	// since a server that starts following a missing move fails.
	PhaseFinish StorageMigrationPhase = "Finish"
)

// StorageMigrationPhases are the phases in the order a move runs them.
var StorageMigrationPhases = []StorageMigrationPhase{PhasePreflight, PhaseReadOnly, PhaseCopy, PhaseStart, PhaseSwitch, PhaseDrain, PhaseCheck, PhaseAllowWrites, PhaseFinish}

const (
	// ConditionReady is True once every phase is done.
	ConditionReady = "Ready"
	// ConditionAborted is Unknown while an abort undoes the move, and True
	// once it has. From the start of an abort, the move never resumes, even
	// if spec.abort is removed. An abort refused because Switch moved a Service is
	// False with reason TooLate, and the move carries on once spec.abort is
	// removed.
	ConditionAborted = "Aborted"
	// ConditionLeasesMoved is True once Switch synced the source's Leases to
	// the destination and the destination's servers may take Lease writes,
	// so an abort syncs them back.
	ConditionLeasesMoved = "LeasesMoved"
	// ConditionServicesMoved is True from just before Switch points the first
	// Service at the destination, so the move knows clients may have seen
	// the destination's revisions even if a Service is pointed back.
	ConditionServicesMoved = "ServicesMoved"
)

// StorageMigrationEndpoint is one side of a move.
type StorageMigrationEndpoint struct {
	// Type is the storage on this side.
	// +kubebuilder:validation:Required
	Type StorageType `json:"type"`

	// DeploymentRef is the Deployment of the API servers on this side.
	// +kubebuilder:validation:Required
	DeploymentRef ObjectReference `json:"deploymentRef"`
}

// ObjectReference names an object in the StorageMigration's namespace.
type ObjectReference struct {
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
}

// StorageMigrationStatus defines the observed state of a StorageMigration.
type StorageMigrationStatus struct {
	// SourceMode is the mode API servers on the source storage follow. A
	// server started with this StorageMigration waits for it before serving.
	// +optional
	SourceMode StorageMode `json:"sourceMode,omitempty"`

	// DestinationMode is the mode API servers on the destination storage
	// follow.
	// +optional
	DestinationMode StorageMode `json:"destinationMode,omitempty"`

	// ModeChange counts the changes to SourceMode and DestinationMode. Each
	// API server reports the count from the status whose mode it took, so
	// the cutover takes a server's answer only once it answers the last
	// change.
	// +optional
	ModeChange int64 `json:"modeChange,omitempty"`

	// LeaseHandoffDeadline is when the Lease handoff under way stops waiting
	// for the destination's servers. Switch sets it as it stops the source's
	// Lease writes, from the Leases' durations. Until the Services move, a
	// Switch that would wait past it fails, and the move aborts.
	// +optional
	LeaseHandoffDeadline *metav1.MicroTime `json:"leaseHandoffDeadline,omitempty"`

	// SourceStorage and DestinationStorage name the storages the cutover
	// reaches, by an etcd cluster's ID or a CockroachDB cluster's ID and
	// database, as the move first saw them. Every server on a side has to
	// report the same, and a cutover that reaches others stops.
	// +optional
	SourceStorage string `json:"sourceStorage,omitempty"`
	// +optional
	DestinationStorage string `json:"destinationStorage,omitempty"`

	// Revision is the source's revision once its servers were read-only with
	// no write under way. The copy reads the source at it.
	// +optional
	Revision int64 `json:"revision,omitempty"`

	// RevisionFloor is where the destination's revisions start, Revision plus
	// RevisionBuffer, once the copy has set it.
	// +optional
	RevisionFloor int64 `json:"revisionFloor,omitempty"`

	// SourceReplicas is how many servers the source had when the destination's
	// started, which is how many the destination starts.
	// +optional
	SourceReplicas int32 `json:"sourceReplicas,omitempty"`

	// SuspendedKustomizations are the Flux Kustomizations, as
	// <namespace>/<name>, that Preflight suspended because they apply the
	// Deployments or the Services. The move never resumes them: once it is
	// done, the cluster differs from what they apply until Git catches up,
	// and after an abort an operator resumes them.
	// +optional
	// +listType=set
	SuspendedKustomizations []string `json:"suspendedKustomizations,omitempty"`

	// Servers are the API servers the move last read, on either side.
	// +optional
	// +listType=map
	// +listMapKey=name
	Servers []StorageMigrationServer `json:"servers,omitempty"`

	// Conditions report the move's progress, one per phase.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// StorageMigrationServer is what an API server last reported about its
// storage.
type StorageMigrationServer struct {
	// Name is the server's pod.
	Name string `json:"name"`
	// Deployment is the Deployment the server belongs to.
	Deployment string `json:"deployment"`
	// ReadOnly is whether the server's storage rejects writes.
	ReadOnly bool `json:"readOnly"`
	// WritesInFlight is how many writes the server had under way, other than
	// to Leases.
	WritesInFlight int64 `json:"writesInFlight"`
	// LeaseWrites is whether the server's storage accepts writes to Leases.
	LeaseWrites bool `json:"leaseWrites"`
	// LeaseWritesInFlight is how many writes to Leases the server had under
	// way.
	LeaseWritesInFlight int64 `json:"leaseWritesInFlight"`
	// Version is the server's version.
	Version string `json:"version,omitempty"`
}

// FollowedByServersFinalizer keeps a StorageMigration that API servers may
// still follow until `milo cutover retire` finds none does.
const FollowedByServersFinalizer = "infrastructure.miloapis.com/followed-by-servers"

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Source",type=string,JSONPath=`.spec.source.type`
// +kubebuilder:printcolumn:name="Source Mode",type=string,JSONPath=`.status.sourceMode`
// +kubebuilder:printcolumn:name="Destination",type=string,JSONPath=`.spec.destination.type`
// +kubebuilder:printcolumn:name="Destination Mode",type=string,JSONPath=`.status.destinationMode`

// StorageMigration is a move of the API server's objects between storages.
// API servers started with one follow the mode its status gives their side,
// and can't start without it. The cutover adds the finalizer
// infrastructure.miloapis.com/followed-by-servers to keep it while they do,
// and `milo cutover retire` removes the finalizer and deletes the
// StorageMigration once none does.
type StorageMigration struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   StorageMigrationSpec   `json:"spec"`
	Status StorageMigrationStatus `json:"status,omitempty"`
}

// ModeFor returns the mode status gives servers on storage t, or "" when it
// gives none.
func (m *StorageMigration) ModeFor(t StorageType) StorageMode {
	switch t {
	case m.Spec.Source.Type:
		return m.Status.SourceMode
	case m.Spec.Destination.Type:
		return m.Status.DestinationMode
	}
	return ""
}

// +kubebuilder:object:root=true

// StorageMigrationList contains a list of StorageMigration.
type StorageMigrationList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []StorageMigration `json:"items"`
}
