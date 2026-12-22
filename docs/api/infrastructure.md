# API Reference

Packages:

- [infrastructure.miloapis.com/v1alpha1](#infrastructuremiloapiscomv1alpha1)

# infrastructure.miloapis.com/v1alpha1

Resource Types:

- [ProjectControlPlane](#projectcontrolplane)

- [StorageMigration](#storagemigration)




## ProjectControlPlane
<sup><sup>[↩ Parent](#infrastructuremiloapiscomv1alpha1 )</sup></sup>






ProjectControlPlane is the Schema for the projectcontrolplanes API.

<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
      <td><b>apiVersion</b></td>
      <td>string</td>
      <td>infrastructure.miloapis.com/v1alpha1</td>
      <td>true</td>
      </tr>
      <tr>
      <td><b>kind</b></td>
      <td>string</td>
      <td>ProjectControlPlane</td>
      <td>true</td>
      </tr>
      <tr>
      <td><b><a href="https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.27/#objectmeta-v1-meta">metadata</a></b></td>
      <td>object</td>
      <td>Refer to the Kubernetes API documentation for the fields of the `metadata` field.</td>
      <td>true</td>
      </tr><tr>
        <td><b>spec</b></td>
        <td>object</td>
        <td>
          ProjectControlPlaneSpec defines the desired state of ProjectControlPlane.<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b><a href="#projectcontrolplanestatus">status</a></b></td>
        <td>object</td>
        <td>
          ProjectControlPlaneStatus defines the observed state of ProjectControlPlane.<br/>
          <br/>
            <i>Default</i>: map[conditions:[map[lastTransitionTime:1970-01-01T00:00:00Z message:Creating a new control plane for the project reason:Creating status:False type:ControlPlaneReady]]]<br/>
        </td>
        <td>false</td>
      </tr></tbody>
</table>


### ProjectControlPlane.status
<sup><sup>[↩ Parent](#projectcontrolplane)</sup></sup>



ProjectControlPlaneStatus defines the observed state of ProjectControlPlane.

<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b><a href="#projectcontrolplanestatusconditionsindex">conditions</a></b></td>
        <td>[]object</td>
        <td>
          Represents the observations of a project control plane's current state.
Known condition types are: "Ready"<br/>
        </td>
        <td>false</td>
      </tr></tbody>
</table>


### ProjectControlPlane.status.conditions[index]
<sup><sup>[↩ Parent](#projectcontrolplanestatus)</sup></sup>



Condition contains details for one aspect of the current state of this API Resource.

<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b>lastTransitionTime</b></td>
        <td>string</td>
        <td>
          lastTransitionTime is the last time the condition transitioned from one status to another.
This should be when the underlying condition changed.  If that is not known, then using the time when the API field changed is acceptable.<br/>
          <br/>
            <i>Format</i>: date-time<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>message</b></td>
        <td>string</td>
        <td>
          message is a human readable message indicating details about the transition.
This may be an empty string.<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>reason</b></td>
        <td>string</td>
        <td>
          reason contains a programmatic identifier indicating the reason for the condition's last transition.
Producers of specific condition types may define expected values and meanings for this field,
and whether the values are considered a guaranteed API.
The value should be a CamelCase string.
This field may not be empty.<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>status</b></td>
        <td>enum</td>
        <td>
          status of the condition, one of True, False, Unknown.<br/>
          <br/>
            <i>Enum</i>: True, False, Unknown<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>type</b></td>
        <td>string</td>
        <td>
          type of condition in CamelCase or in foo.example.com/CamelCase.<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>observedGeneration</b></td>
        <td>integer</td>
        <td>
          observedGeneration represents the .metadata.generation that the condition was set based upon.
For instance, if .metadata.generation is currently 12, but the .status.conditions[x].observedGeneration is 9, the condition is out of date
with respect to the current state of the instance.<br/>
          <br/>
            <i>Format</i>: int64<br/>
            <i>Minimum</i>: 0<br/>
        </td>
        <td>false</td>
      </tr></tbody>
</table>

## StorageMigration
<sup><sup>[↩ Parent](#infrastructuremiloapiscomv1alpha1 )</sup></sup>






StorageMigration is a move of the API server's objects between storages.
API servers started with one follow the mode its status gives their side,
and can't start without it. The cutover adds the finalizer
infrastructure.miloapis.com/followed-by-servers to keep it while they do,
and `milo cutover retire` removes the finalizer and deletes the
StorageMigration once none does.

<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
      <td><b>apiVersion</b></td>
      <td>string</td>
      <td>infrastructure.miloapis.com/v1alpha1</td>
      <td>true</td>
      </tr>
      <tr>
      <td><b>kind</b></td>
      <td>string</td>
      <td>StorageMigration</td>
      <td>true</td>
      </tr>
      <tr>
      <td><b><a href="https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.27/#objectmeta-v1-meta">metadata</a></b></td>
      <td>object</td>
      <td>Refer to the Kubernetes API documentation for the fields of the `metadata` field.</td>
      <td>true</td>
      </tr><tr>
        <td><b><a href="#storagemigrationspec">spec</a></b></td>
        <td>object</td>
        <td>
          StorageMigrationSpec defines a move of the API server's objects from one
storage to another.<br/>
          <br/>
            <i>Validations</i>:<li>self.source.type != self.destination.type: source and destination must be different storage types</li>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b><a href="#storagemigrationstatus">status</a></b></td>
        <td>object</td>
        <td>
          StorageMigrationStatus defines the observed state of a StorageMigration.<br/>
        </td>
        <td>false</td>
      </tr></tbody>
</table>


### StorageMigration.spec
<sup><sup>[↩ Parent](#storagemigration)</sup></sup>



StorageMigrationSpec defines a move of the API server's objects from one
storage to another.

<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b><a href="#storagemigrationspecdestination">destination</a></b></td>
        <td>object</td>
        <td>
          Destination is the storage the move ends on. It can't change, as Source
can't.<br/>
          <br/>
            <i>Validations</i>:<li>self == oldSelf: destination is immutable</li>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>revisionBuffer</b></td>
        <td>integer</td>
        <td>
          RevisionBuffer is how far above the source's revision at the freeze the
destination's revisions start. It has to exceed how far the source's
revision can move until no server on the source is left, which Lease
writes keep moving until Switch. Preflight measures how fast the
source's revision moves, and refuses a buffer under twice as far as it
can move before the move's last source server stops.<br/>
          <br/>
            <i>Validations</i>:<li>self == oldSelf: revisionBuffer is immutable</li>
            <i>Format</i>: int64<br/>
            <i>Minimum</i>: 1<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b><a href="#storagemigrationspecservicerefsindex">serviceRefs</a></b></td>
        <td>[]object</td>
        <td>
          ServiceRefs are the Services that route to the API servers. Start narrows
each to the source Deployment's labels before the destination's servers
start, and Switch moves each to the destination Deployment's labels.<br/>
          <br/>
            <i>Validations</i>:<li>self == oldSelf: serviceRefs is immutable</li>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b><a href="#storagemigrationspecsource">source</a></b></td>
        <td>object</td>
        <td>
          Source is the storage the move starts from. The cutover and the servers
pick their side from it, so it can't change.<br/>
          <br/>
            <i>Validations</i>:<li>self == oldSelf: source is immutable</li>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>abort</b></td>
        <td>boolean</td>
        <td>
          Abort undoes a move whose Switch hasn't pointed a Service at the
destination: the source's servers go back to read-write, the
destination's stop, and the destination's copy is removed. From then
on, going back is a StorageMigration the other way. A move aborts on
its own, too, when ReadOnly, Copy, Start or Switch fails before a
Service points at the destination, since writes stay held until it
ends. Past Switch, it goes back to the source on its own only when
Drain finds the source's revision at the floor, with reason
FloorPassed: the source's revision is raised past every one the
destination gave out, and the destination's servers stop listening
before the source takes writes.<br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b>copyTimeout</b></td>
        <td>string</td>
        <td>
          CopyTimeout is how long Copy may run before the move aborts on its own,
so a copy that keeps failing or never finishes doesn't hold writes. A
copy still under way when it runs out is canceled. A Copy that fails
aborts the move at once. Preflight refuses 0 or less, since the revision
buffer has to cover the longest Copy.<br/>
          <br/>
            <i>Default</i>: 5m<br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b><a href="#storagemigrationspecetcdbackup">etcdBackup</a></b></td>
        <td>object</td>
        <td>
          EtcdBackup is the etcd backup Preflight requires a recent copy of. An
operator runs it just before the move.<br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b>gates</b></td>
        <td>[]enum</td>
        <td>
          Gates are phases the move doesn't start until they're removed.<br/>
          <br/>
            <i>Enum</i>: Preflight, ReadOnly, Copy, Start, Switch, Drain, Check, AllowWrites, Finish<br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b>startTimeout</b></td>
        <td>string</td>
        <td>
          StartTimeout is how long Start waits for the destination's servers to
be ready before the move aborts on its own, so servers that never start
don't hold writes. It bounds the other waits on servers while writes are
held the same way: ReadOnly's for the source's servers to stop writes,
and Switch's, after its watch hold, for the destination's servers until
Leases move. A Start that fails aborts the move at once. Preflight
refuses 0 or less, since the revision buffer has to cover the longest
of each.<br/>
          <br/>
            <i>Default</i>: 5m<br/>
        </td>
        <td>false</td>
      </tr></tbody>
</table>


### StorageMigration.spec.destination
<sup><sup>[↩ Parent](#storagemigrationspec)</sup></sup>



Destination is the storage the move ends on. It can't change, as Source
can't.

<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b><a href="#storagemigrationspecdestinationdeploymentref">deploymentRef</a></b></td>
        <td>object</td>
        <td>
          DeploymentRef is the Deployment of the API servers on this side.<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>type</b></td>
        <td>enum</td>
        <td>
          Type is the storage on this side.<br/>
          <br/>
            <i>Enum</i>: Etcd, CockroachDB<br/>
        </td>
        <td>true</td>
      </tr></tbody>
</table>


### StorageMigration.spec.destination.deploymentRef
<sup><sup>[↩ Parent](#storagemigrationspecdestination)</sup></sup>



DeploymentRef is the Deployment of the API servers on this side.

<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b>name</b></td>
        <td>string</td>
        <td>
          <br/>
        </td>
        <td>true</td>
      </tr></tbody>
</table>


### StorageMigration.spec.serviceRefs[index]
<sup><sup>[↩ Parent](#storagemigrationspec)</sup></sup>



ObjectReference names an object in the StorageMigration's namespace.

<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b>name</b></td>
        <td>string</td>
        <td>
          <br/>
        </td>
        <td>true</td>
      </tr></tbody>
</table>


### StorageMigration.spec.source
<sup><sup>[↩ Parent](#storagemigrationspec)</sup></sup>



Source is the storage the move starts from. The cutover and the servers
pick their side from it, so it can't change.

<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b><a href="#storagemigrationspecsourcedeploymentref">deploymentRef</a></b></td>
        <td>object</td>
        <td>
          DeploymentRef is the Deployment of the API servers on this side.<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>type</b></td>
        <td>enum</td>
        <td>
          Type is the storage on this side.<br/>
          <br/>
            <i>Enum</i>: Etcd, CockroachDB<br/>
        </td>
        <td>true</td>
      </tr></tbody>
</table>


### StorageMigration.spec.source.deploymentRef
<sup><sup>[↩ Parent](#storagemigrationspecsource)</sup></sup>



DeploymentRef is the Deployment of the API servers on this side.

<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b>name</b></td>
        <td>string</td>
        <td>
          <br/>
        </td>
        <td>true</td>
      </tr></tbody>
</table>


### StorageMigration.spec.etcdBackup
<sup><sup>[↩ Parent](#storagemigrationspec)</sup></sup>



EtcdBackup is the etcd backup Preflight requires a recent copy of. An
operator runs it just before the move.

<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b>cronJobName</b></td>
        <td>string</td>
        <td>
          CronJobName is the CronJob's name. A Job it owns, scheduled or created
from it by hand, counts once it completes.<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>maxAge</b></td>
        <td>string</td>
        <td>
          MaxAge is how long before Preflight such a Job may have completed.<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>namespace</b></td>
        <td>string</td>
        <td>
          Namespace is the CronJob's namespace.<br/>
        </td>
        <td>true</td>
      </tr></tbody>
</table>


### StorageMigration.status
<sup><sup>[↩ Parent](#storagemigration)</sup></sup>



StorageMigrationStatus defines the observed state of a StorageMigration.

<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b><a href="#storagemigrationstatusconditionsindex">conditions</a></b></td>
        <td>[]object</td>
        <td>
          Conditions report the move's progress, one per phase.<br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b>destinationMode</b></td>
        <td>enum</td>
        <td>
          DestinationMode is the mode API servers on the destination storage
follow.<br/>
          <br/>
            <i>Enum</i>: ReadWrite, ReadOnlyExceptLeases, ReadOnly<br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b>destinationStorage</b></td>
        <td>string</td>
        <td>
          <br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b>leaseHandoffDeadline</b></td>
        <td>string</td>
        <td>
          LeaseHandoffDeadline is when the Lease handoff under way stops waiting
for the destination's servers. Switch sets it as it stops the source's
Lease writes, from the Leases' durations. Until the Services move, a
Switch that would wait past it fails, and the move aborts.<br/>
          <br/>
            <i>Format</i>: date-time<br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b>modeChange</b></td>
        <td>integer</td>
        <td>
          ModeChange counts the changes to SourceMode and DestinationMode. Each
API server reports the count from the status whose mode it took, so
the cutover takes a server's answer only once it answers the last
change.<br/>
          <br/>
            <i>Format</i>: int64<br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b>revision</b></td>
        <td>integer</td>
        <td>
          Revision is the source's revision once its servers were read-only with
no write under way. The copy reads the source at it.<br/>
          <br/>
            <i>Format</i>: int64<br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b>revisionFloor</b></td>
        <td>integer</td>
        <td>
          RevisionFloor is where the destination's revisions start, Revision plus
RevisionBuffer, once the copy has set it.<br/>
          <br/>
            <i>Format</i>: int64<br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b><a href="#storagemigrationstatusserversindex">servers</a></b></td>
        <td>[]object</td>
        <td>
          Servers are the API servers the move last read, on either side.<br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b>sourceMode</b></td>
        <td>enum</td>
        <td>
          SourceMode is the mode API servers on the source storage follow. A
server started with this StorageMigration waits for it before serving.<br/>
          <br/>
            <i>Enum</i>: ReadWrite, ReadOnlyExceptLeases, ReadOnly<br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b>sourceReplicas</b></td>
        <td>integer</td>
        <td>
          SourceReplicas is how many servers the source had when the destination's
started, which is how many the destination starts.<br/>
          <br/>
            <i>Format</i>: int32<br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b>sourceStorage</b></td>
        <td>string</td>
        <td>
          SourceStorage and DestinationStorage name the storages the cutover
reaches, by an etcd cluster's ID or a CockroachDB cluster's ID and
database, as the move first saw them. Every server on a side has to
report the same, and a cutover that reaches others stops.<br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b>suspendedKustomizations</b></td>
        <td>[]string</td>
        <td>
          SuspendedKustomizations are the Flux Kustomizations, as
<namespace>/<name>, that Preflight suspended because they apply the
Deployments or the Services. The move never resumes them: once it is
done, the cluster differs from what they apply until Git catches up,
and after an abort an operator resumes them.<br/>
        </td>
        <td>false</td>
      </tr></tbody>
</table>


### StorageMigration.status.conditions[index]
<sup><sup>[↩ Parent](#storagemigrationstatus)</sup></sup>



Condition contains details for one aspect of the current state of this API Resource.

<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b>lastTransitionTime</b></td>
        <td>string</td>
        <td>
          lastTransitionTime is the last time the condition transitioned from one status to another.
This should be when the underlying condition changed.  If that is not known, then using the time when the API field changed is acceptable.<br/>
          <br/>
            <i>Format</i>: date-time<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>message</b></td>
        <td>string</td>
        <td>
          message is a human readable message indicating details about the transition.
This may be an empty string.<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>reason</b></td>
        <td>string</td>
        <td>
          reason contains a programmatic identifier indicating the reason for the condition's last transition.
Producers of specific condition types may define expected values and meanings for this field,
and whether the values are considered a guaranteed API.
The value should be a CamelCase string.
This field may not be empty.<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>status</b></td>
        <td>enum</td>
        <td>
          status of the condition, one of True, False, Unknown.<br/>
          <br/>
            <i>Enum</i>: True, False, Unknown<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>type</b></td>
        <td>string</td>
        <td>
          type of condition in CamelCase or in foo.example.com/CamelCase.<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>observedGeneration</b></td>
        <td>integer</td>
        <td>
          observedGeneration represents the .metadata.generation that the condition was set based upon.
For instance, if .metadata.generation is currently 12, but the .status.conditions[x].observedGeneration is 9, the condition is out of date
with respect to the current state of the instance.<br/>
          <br/>
            <i>Format</i>: int64<br/>
            <i>Minimum</i>: 0<br/>
        </td>
        <td>false</td>
      </tr></tbody>
</table>


### StorageMigration.status.servers[index]
<sup><sup>[↩ Parent](#storagemigrationstatus)</sup></sup>



StorageMigrationServer is what an API server last reported about its
storage.

<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b>deployment</b></td>
        <td>string</td>
        <td>
          Deployment is the Deployment the server belongs to.<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>leaseWrites</b></td>
        <td>boolean</td>
        <td>
          LeaseWrites is whether the server's storage accepts writes to Leases.<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>leaseWritesInFlight</b></td>
        <td>integer</td>
        <td>
          LeaseWritesInFlight is how many writes to Leases the server had under
way.<br/>
          <br/>
            <i>Format</i>: int64<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>name</b></td>
        <td>string</td>
        <td>
          Name is the server's pod.<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>readOnly</b></td>
        <td>boolean</td>
        <td>
          ReadOnly is whether the server's storage rejects writes.<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>writesInFlight</b></td>
        <td>integer</td>
        <td>
          WritesInFlight is how many writes the server had under way, other than
to Leases.<br/>
          <br/>
            <i>Format</i>: int64<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>version</b></td>
        <td>string</td>
        <td>
          Version is the server's version.<br/>
        </td>
        <td>false</td>
      </tr></tbody>
</table>
