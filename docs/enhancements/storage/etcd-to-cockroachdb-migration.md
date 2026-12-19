---
status: proposed
---

# Moving Milo's storage from etcd to CockroachDB

> Tracks [milo#596](https://github.com/milo-os/milo/issues/596). Builds on [CockroachDB storage for Milo's API server](cockroachdb-storage.md), which replaces its short cutover section.

## Summary

This RFC describes how a running Milo moves its objects from etcd to CockroachDB without downtime, and how it goes back if it has to.

Reads, watches and leader-election Leases keep working for the whole move, and other writes are held for about a minute. A cutover Job copies Milo's keys into CockroachDB with their resource versions, compares the copy, starts CockroachDB-backed API servers beside the etcd-backed ones, moves traffic over and allows writes again. On a move to CockroachDB, watches resume on the new servers without listing again.

A `StorageMigration` resource describes each move, and the Job works through it phase by phase, stopping at gates an operator removes. Going back is another `StorageMigration` in the opposite direction, through the same phases. Rehearsals in an environment built like production come before staging.

## Problem

The storage RFC settles that the move is one coordinated cutover, and leaves the details open. Production adds the constraints that decide them:

- **Reads can't go down.** Every part of the platform reads through Milo, users included, so failed reads are an outage. Holding writes for about a minute is acceptable.
- **No write pause exists today.** Almost all of Milo's requests come from clients in the `system:masters` group, which API Priority and Fairness exempts, so it can't hold writes back. Milo has no read-only mode.
- **Several controllers keep their leader-election Leases in Milo,** some with short leases, so a pause that also stops Lease writes restarts them.
- **API servers take tens of seconds to become ready,** so the new servers have to start while the old ones still serve.
- **Clients hold long-lived connections,** and edge cells connect through TLS passthrough, so switching a Service alone doesn't move existing connections.
- **Clients hold many watches,** so every watch that has to list again adds load at the worst moment.
- **etcd is shared.** Other API servers keep their data in the same etcd under their own prefixes, and keep using it after the move. etcd's revision keeps moving with their writes while Milo is paused. Milo's keys sit under `/datum-core` for shared resources and `/projects/<name>` for each project.
- **Clients act on what they read.** Controllers delete what a list no longer shows, and other systems key their records by object UID, so a partial or altered copy would cause real damage, not just errors.
- **GitOps owns the API servers' Deployments and Services,** and would undo the selector and replica changes a move makes.

## Design

### How a move works

1. The etcd-backed API servers become read-only, except for Lease writes. They keep serving reads and watches.
2. The cutover copies Milo's keys into CockroachDB at the freeze revision, with their resource versions, and compares the copy.
3. CockroachDB-backed API servers start beside the old ones, read-only.
4. Lease writes move to the new servers, then the Services do, and the old servers drain, so their clients reconnect to the new ones.
5. Once no old server takes requests, the cutover compares both storages again and allows writes on the new servers.

Writes other than Leases are held from step 1 to step 5, and reads keep working throughout. The sections below cover the read-only mode, the copy and its checks, how resource versions carry over, the resource the cutover works from, what clients see, and how to go back.

### Read-only mode

Milo gains a read-only mode, enforced where the server writes to storage. A guard wraps every resource's storage, so it covers loopback writes, admission side effects and anything that writes to storage directly, with no list of exceptions to keep. A server runs in one of three modes:

- **ReadWrite** serves everything, as today.
- **ReadOnlyExceptLeases** answers `429` with a retry hint to every write that would persist, except writes to `coordination.k8s.io` Leases, so leader election keeps working.
- **ReadOnly** rejects every write, Leases and the server's own included.

Requests that store nothing, such as TokenReview and SubjectAccessReview, pass in every mode, so aggregated API servers keep authenticating through Milo. Admission that would time out while storage is read-only, such as quota, answers `429` as well, so clients retry instead of failing.

A server follows a mode only when it is started with `--storage-migration=<namespace>/<name>`. Without that flag, which is the normal case, a server is always read-write and never consults the hosting cluster.

A server with the flag picks its side by comparing its storage engine with the resource's source and destination, reads its mode from the resource's status, and isn't ready until it has read it once. It keeps its last mode if the resource becomes unreadable. It exports its mode, its writes in flight and the count of mode changes it has followed as metrics, which the cutover reads from every pod. The cutover takes a server's answer only once it reports the latest change, so a slow server can't answer for a mode since undone. A server that starts read-only skips start-up work that writes, such as the CRD bootstrap, so it still becomes ready.

While read-only, an etcd-backed server asks etcd for watch progress every few seconds, so its watch caches and their bookmarks advance past the freeze even for resources nobody writes. A server that refuses a Lease write because Leases moved to the other side closes the connection, so the leader reconnects through the Service to a server that takes it.

### Copy and checks

The copy reads Milo's keys from etcd at one revision, the freeze revision, described in the next section.

- **Keys.** A key under `/projects/<name>/` goes to that project, and a key under `/datum-core/` goes to the shared scope. The copy touches nothing else in etcd.
- **Values** are copied as bytes. Both backends encode and authenticate values the same way, so the same bytes are valid on both sides.
- **Resource versions.** Each object keeps its etcd revision, so preconditions clients hold keep working.
- **Speed.** Parallel writers insert in batches capped by count and by bytes, so one large project can't exceed CockroachDB's message limit.
- **No expiring keys.** Read-only mode can't stop etcd from expiring a key attached to a lease, so Milo must store none. Preflight checks this, and the copy refuses any it meets.

Two comparisons guard the move. Both read every Milo key on both sides and name the keys that are missing, extra or changed, leaving out Leases, which keep changing on purpose:

- **Compare,** at the end of Copy, proves the copy matches etcd at the freeze revision.
- **Check,** after the old servers drain, proves nothing changed either storage since. A second comparison can't be quietly broken by a disconnect or a compaction, as a watch on etcd's history could.

The copy and the compare can run against live etcd ahead of time, without changing anything, to measure their duration on real data and hardware.

### Revisions

Clients treat a resource version as a position in a stream of changes. A client that resumes a watch from revision X expects every change after X, and nothing at or before it. The move has to keep that true while clients switch from etcd's revisions to CockroachDB's.

etcd keeps one revision for the whole cluster, while CockroachDB counts each project separately. The move uses three values:

- **The freeze revision** is etcd's revision once every etcd-backed server is read-only with no writes in flight. Milo's data, Leases aside, doesn't change after it.
- **The floor** is where every project's revisions in CockroachDB start, new projects included.
- **The buffer** is the gap between them. It covers how far etcd's revision moves until no old server is left, from the other API servers' writes and Milo's Lease writes until Switch.

For example, with the freeze at 1,000 and a buffer of 500, the floor is 1,500. Until they drain, the old servers keep answering with etcd's revision, which climbs past 1,000 but stays below 1,500. The new servers treat a revision by the range it falls in:

| A client holds | Which means | The new servers |
|---|---|---|
| Below 1,000 | It was read before the freeze, and may miss Milo changes since | Answer `410`, and the client lists again |
| 1,000 to 1,499 | It was read from an old server after the freeze, when Milo's data had stopped changing | Resume the watch from 1,500 |
| 1,500 and above | It was read from a new server | Serve it as usual |

Exact reads and list continue tokens from the old servers get `410` in any range, since the new servers keep no history from before the floor.

Four rules keep those ranges true:

- **No revision from an old server reaches the floor.** Otherwise it would look like one of CockroachDB's own, and a watch resuming from it would skip changes. Preflight measures how fast etcd's revision moves, and refuses a buffer under twice what the longest move could use: the copy and start timeouts, the watch hold, the old servers' shutdown and a margin. Switch and Check confirm etcd's revision is still below the floor.
- **Leases are written above the floor.** Leases keep changing after the freeze, so Switch copies their latest state above the floor, and a resumed Lease watch sees it.
- **Every open watch reaches the freeze before it moves.** A watch on an etcd-backed server learns its cache's revision through bookmarks, about once a minute. Switch waits a bookmark interval after the freeze, and the progress requests keep each cache current, so every open watch holds the freeze revision or later.
- **The floor is stored with the data.** Copy writes the freeze revision and the floor to a one-row table before any server starts, and every server reads it when it opens storage. A project with no counter row, new or copied with no keys, starts at the floor. Imported rows sit below the floor, so the watch feed never replays them.

### The StorageMigration resource and the cutover

The cutover is `milo cutover run`, a controller-runtime reconciler that runs as a Job in the hosting cluster, added for a move and gone after it. It can't live in Milo's controller manager, which depends on the Milo it is moving. Any leader-election Lease it takes lives in the hosting cluster. The Job reaches etcd and CockroachDB with the credentials each set of API servers already uses. It has permission to read and patch the two Deployments and the Services, list the API server pods and read their metrics, and suspend the Flux Kustomizations that apply them.

```yaml
apiVersion: infrastructure.miloapis.com/v1alpha1
kind: StorageMigration
metadata:
  name: milo-storage
spec:
  source:
    type: Etcd
    deploymentRef:
      name: milo-apiserver              # the API servers the move starts from
  destination:
    type: CockroachDB
    deploymentRef:
      name: milo-apiserver-cockroachdb  # the API servers the move ends on
  serviceRefs:                          # every Service that routes to them
    - name: milo-apiserver
    - name: milo-apiserver-passthrough
  revisionBuffer: 1000000
  copyTimeout: 5m                       # the move aborts on its own past these
  startTimeout: 5m
  etcdBackup:                           # Preflight wants a recent Job of it
    namespace: etcd-system
    cronJobName: etcd-backup
    maxAge: 1h
  gates: [Preflight, Finish]            # phases that wait until removed
status:
  sourceMode: ReadOnlyExceptLeases
  destinationMode: ReadOnly
  modeChange: 2                         # servers report the change they follow
  leaseHandoffDeadline: null            # set while Switch hands Leases over
  revision: 2045664853                  # the freeze revision
  revisionFloor: 2046664853
  sourceReplicas: 3
  suspendedKustomizations:
    - flux-system/milo-control-plane
  servers:                              # every API server pod, from its metrics
    - name: <pod>
      deployment: milo-apiserver
      readOnly: true
      writesInFlight: 0
      leaseWrites: true
  conditions:                           # one per phase, plus Ready
    - type: Copy
      status: "True"
      reason: Done
      message: Copied in 13s and compared 82972 objects in 4s
```

The resource is namespaced, and its references point at objects in its own namespace. Each phase reports a condition of its own, with the reason and what it found. `LeasesMoved` records that Leases moved, `ServicesMoved` that Switch is about to point a Service at the destination, `Aborted` that an abort ran or was refused, and `Ready` that the move is done. Gates hold a phase until they are removed, directly or through Git.

| Phase | What the cutover does | Writes |
|---|---|---|
| Preflight | Checks what the move needs, listed below, and suspends the Flux Kustomizations that would undo the move. | accepted |
| ReadOnly | Sets the source servers to ReadOnlyExceptLeases and waits until every pod's metrics show it with no writes in flight. Records the freeze revision. | held from here |
| Copy | Copies Milo's keys at the freeze revision, stores the floor, and compares. | held |
| Start | Narrows each Service to the source's servers, since both sets share labels, then scales the destination to the source's replicas, read-only, and waits until they are ready. | held |
| Switch | Waits a bookmark interval after the freeze, moves Lease writes and the Leases to the destination, and points the Services at it. | held |
| Drain | Scales the source to zero and waits until none of its servers accepts a connection. Open watches finish draining after that. | held |
| Check | Compares both storages again, and confirms etcd's revision is below the floor. | held |
| AllowWrites | Sets the destination servers to read-write. | accepted |
| Finish | Waits for the source servers to exit, removes what would stop the next move, and marks the move done. | accepted |

Preflight checks, while writes still work:

- the cutover's permissions for every step
- the source servers' version, etcd prefix and shutdown timing, and that they follow this move
- the destination's flags, and that it has no servers yet
- that the Services route to the source
- a recent etcd backup
- CockroachDB's license
- the buffer, against etcd's measured revision rate
- both storages' health

Each phase is idempotent, and the status holds its progress, so a Job that restarts continues where it stopped. Copy and Start abort the move on their own past their timeouts, so a stuck phase doesn't hold writes. From Switch on, the cutover stops for an operator if something outside the move scales the destination down, points a Service back or scales the source up again.

`spec.abort` undoes a move until Switch records `ServicesMoved`, just before it points the first Service at the destination: the source goes back to read-write, the destination's servers stop, and its copy is removed. After that, clients may hold CockroachDB's revisions even if a Service is pointed back, so the abort is refused, and going back is a move the other way. An abort, once started, always finishes.

A gate on a phase inside the write pause holds writes while it waits, so production gates only Preflight and Finish. Rehearsals gate anywhere.

### The Lease handoff

Leader election keeps working only if Lease writes have somewhere to go for nearly the whole move. Switch hands them over in four steps:

1. It copies the Leases to the destination while their holders still renew them on the source.
2. It stops the source's Lease writes, and waits until every source server reports it stopped.
3. It writes to the destination only the Leases that changed since the first copy, and lets the destination take Lease writes. `LeasesMoved` records this.
4. It waits until every ready destination server reports it takes Lease writes, records `ServicesMoved` and points the Services at them.

Leaders can't renew between steps 2 and 4, since their clients still reach only the source. Step 2 records a deadline in the status: a third of the shortest duration of a held Lease, capped at 5 seconds, so leaders with leader election's default timings keep their Leases through the gap. The handoff copies only what changed after the first copy, and reads on CockroachDB only the projects the copy recorded, so it stays short as stores grow.

The deadline bounds how long Switch waits for servers, not the commit:

- Before step 3 ends, a handoff past the deadline gives the source its Lease writes back, and Switch fails.
- After step 3, Switch commits as soon as the destination's servers answer, even past the deadline, since aborting would copy every Lease back and hold writes longer. It fails only when it would wait past the deadline for a destination server that isn't ready or doesn't answer.

A cutover that restarts during the handoff, or finds etcd compacted the changes it needed, gives the source its Lease writes back and starts over. It does this before reaching either storage, so a destination that is down can't keep the source frozen. Each retry waits until every source server takes Lease writes again, plus leader election's retry period, so leaders renew between two attempts. Every step that changes Lease writes or Leases requires the mode change its handoff started from, so a cutover that lost its leadership can't act for a handoff a newer one started.

An abort after `LeasesMoved` stops the destination's Lease writes, copies every Lease back and only then gives the source its writes back. A destination server that doesn't report it stopped within 5 seconds, because it is frozen or unreachable, is scaled away and its pod deleted with a second's grace, so it can't hold the abort for its whole shutdown. The copy back has no deadline, since the source can't take Lease writes before it holds the destination's Leases, so with many Leases some leaders can miss a renewal.

### What clients see

- **Reads and watches keep working** throughout, from the old servers, then both, then the new ones.
- **Writes get `429` for about a minute,** from ReadOnly to AllowWrites. client-go and the gateway retry on their own. The pause is mostly the watch hold at Switch, which Copy and Start run inside, plus the old servers' shutdown delay.
- **Leader election keeps working.** Leases stay writable throughout, on the source until Switch and on the destination after it.
- **Watches resume** on the new servers. Only a watch older than the freeze, and revision-pinned reads from the old servers, get `410` and list again.
- **Lease reads can lag** for a client still connected to an old server between Switch and Drain, by up to the time the old servers take to stop listening.
- **A few writes fail without an answer** when the old servers stop, as in any rollout: a server shutting down closes connections mid-request, and some admission steps call the server itself and get a `500` once its listener closes. A retry settles them.
- **A burst of writes** follows AllowWrites as controllers catch up.

### Going back

Going back is a `StorageMigration` from CockroachDB to etcd, through the same phases. etcd's revision has to end above everything CockroachDB issued, however long it ran, and Milo's prefixes have to end up matching CockroachDB exactly.

- **Preflight raises etcd's revision** past CockroachDB's highest revision plus the buffer, with a run of writes to a key outside Milo's prefixes, compacting as it goes and stopping before etcd's database nears its quota. It runs while writes still work, so the pause doesn't grow with how long CockroachDB ran.
- **Copy mirrors** CockroachDB's objects into Milo's prefixes, writing every live object and deleting keys CockroachDB doesn't have, then compacts etcd at the floor and writes a marker. Compacting at the floor ends every watch from before, and leaves the other API servers' history after it.
- **Compare and Check** match by value, and confirm no Milo key in etcd changed after the mirror.
- **Finish** empties CockroachDB, so the next move can import into it.

Two conditions sit partly outside Preflight. Milo has to forward Events rather than store them, since stored Events expire, and Preflight refuses an expiring object only while writes still work. And etcd needs room for the raise plus Milo's objects, with their earlier values kept until compaction. Preflight checks the raise and the largest object, but not the whole mirror, so the runbook checks it against etcd's quota before the window.

The other API servers on etcd stay up throughout. Every Milo client lists again once, because no revision from CockroachDB is valid on etcd, and the etcd-backed servers' watch caches start cold.

`etcdutl snapshot restore` with a revision bump stays the manual recovery if etcd itself is lost. It drops every write since the snapshot, so the cutover never does it.

## The operator's role

An operator runs the move, and announces the window beforehand. The cutover does the work, and the operator decides when it may go on.

The cutover comes with a runbook, used in every rehearsal. It names the dashboards and checks for each gate, and gives the manual steps for every phase with `milo cutover`, `etcdctl` and `cockroach sql`. The operator's steps:

1. **Ahead of the window,** apply the `StorageMigration` with its Preflight gate, then declare in Git:
   - the destination Deployment, at zero replicas
   - `--storage-migration` on both Deployments, which can't become ready until the resource exists
   - a watch termination grace of at most 15 seconds, and a termination grace period above the shutdown delay plus that grace
   - readiness probes every 2 seconds
2. **Before the window,** run the etcd backup, and make room on the API server nodes for both sets of servers at once, with Milo's image already pulled, so Start doesn't wait on nodes.
3. **Remove the Preflight gate.** Preflight reports what it found, what it suspended and what would make the move slower. The move then runs to the Finish gate.
4. **After writes are allowed,** watch relists, lease recovery and errors, and remove the Finish gate once they settle.
5. **Afterwards,** make the destination the declared state in Git, remove `--storage-migration` from both Deployments, resume the Kustomizations Preflight suspended, and delete the resource.

The cutover guards against failures of the storages, the servers and its own Job, but not against changes made around it while a move runs. The operator keeps to these:

- Only the cutover writes the status, and the operator changes the spec only to remove a gate, retry a failed phase or abort.
- Nobody deletes or replaces the resource while its Job runs. The Job exits and leaves both storages as they are.
- Storage addresses don't change. A server reads which storage it reaches once, at start-up, and the cutover checks every server against the storages it recorded.
- Admission lets the cutover patch the Services and scale the Deployments. Preflight checks its permissions, not admission webhooks.
- Gates are set before their phase starts, and the timeouts stay as Preflight sized the buffer on.
- Nothing else writes to the destination during a move.

The operator can stop the move before any phase it hasn't started by adding a gate with that phase's name, or undo it with `spec.abort` before Switch. At any point they can work on the stores directly, with the `milo cutover` subcommands (`import`, `compare`, `raise-revision`, `reset-cockroachdb`), `etcdctl` and `cockroach sql`.

## Rehearsal

Rehearsals answer one question: does the move run correctly in an environment that behaves like production?

- **Production's definitions.** A dedicated cluster is built from the infrastructure repository's production overlays, with secrets and endpoints swapped, so the Milo bundle, flags, feature gates, webhooks, API services, etcd setup and lease timings match production.
- **Staging's data.** Restored from staging's etcd backups, which keep the key layout, the other API servers' prefixes and the revision height, without production's sensitive data.
- **Real clients and a checker.** Milo's controllers and the edge path run against it, beside a checker that writes, reads back every acknowledged write over held connections, and watches.

A rehearsal passes when:

- no read goes unanswered for longer than a normal retry
- no acknowledged write is lost or late, and writes that fail without an answer only do so when a server stops
- no watch goes back in revision or misses a write
- stale Lease reads happen only between the Lease handoff and Drain
- Lease renewals stay within their renew deadline
- the write pause meets its target
- controllers recover within a set time

Each series goes back at least once, and runs failure injection:

- the cutover killed mid-phase, and killed during the Lease handoff
- two cutovers overlapping during a handoff
- a source or destination server killed in the pause, and a CockroachDB node killed during Copy
- a source server slow to follow a mode change across a handoff retry
- etcd compacted past the Lease copy before the final sync
- a destination server cut off from the hosting cluster, or with its metrics unanswered, after Leases moved
- each timeout Before staging, moves in both directions run cleanly in consecutive rehearsals. On staging, a first run gated at ReadOnly checks Preflight against the real environment and aborts.

## Alternatives

| Alternative | Why it lost |
|---|---|
| Cut the old servers off, then switch | Every request fails for a few seconds. Draining after the switch keeps reads up, and comparing after the drain gives the same safety. |
| Stop the world | No read-only mode to build, but reads go down for the whole window. |
| Move one project at a time | Short pauses and a real canary, but both backends in every server, runtime storage swaps, and still a global pause for the shared scope. |
| Keep CockroachDB in sync ahead of time | Warm servers' start-up writes race the catch-up, revisions have to stay consecutive per project, and it needs a standby mode. Copy runs inside the watch hold, so a sync wouldn't shorten the pause. |
| Follow etcd's watch instead of copying | Exact deletes, but reconnects, checkpoints and compaction to handle, for data that copies in seconds. |
| Enforce read-only mode in admission | Writes that skip admission, such as loopback start-up work and direct storage writers, would need a list of exceptions. The storage guard needs none. |
| Hold Lease writes too | Every controller with a short lease restarts in every move. |
| Start the destination's servers before the freeze | Shorter Start, but a server opened before Copy caches state from before the import, and its start-up writes land in storage Copy expects empty. |
| Every client lists again once | No resume rules, but one list per open watch at the moment the new servers are coldest. |
| Servers always follow a mode | Every server would depend on the hosting cluster at start-up, for something only a migration needs. |
| Run the move from CI or an engineer's terminal | A run that dies mid-window can't pick up where it stopped, and its progress lives only in a log. A Job resumes from the status. |
| Go back by restoring etcd with a revision bump | No limit on the gap, but the other API servers on etcd go down for the restore. Raising the revision in Preflight costs minutes while writes still work. |
| Make the storage itself read-only, through etcd's per-prefix permissions and CockroachDB privileges | Writes would fail with an internal error instead of `429`. |

## Failure modes

| Failure | What clients see | Recovery |
|---|---|---|
| Preflight finds a problem | Nothing | Fix it and remove the gate again |
| Some servers don't go read-only | Writes succeed on some servers | `spec.abort`, then retry |
| Copy fails or the compare names a key | Writes stay held | The move waits for an operator, or aborts on its own at `copyTimeout` |
| Destination servers don't become ready | Writes stay held | The move aborts on its own at `startTimeout` |
| The cutover Job dies mid-move | The move pauses | The Job restarts and resumes from the status |
| The Lease handoff runs past its deadline | Leaders miss a renewal | The source gets its Lease writes back, Switch fails and the move aborts |
| A destination server stops answering after Leases moved | Leaders miss a renewal | The move aborts, and the abort deletes that server's pod before copying Leases back |
| Something undoes the move, such as a GitOps reconcile | Depends on what changed | The move stops for an operator, who restores the move's state |
| A source server doesn't drain | Writes stay held, reads work | Delete the pod after its grace period |
| etcd's revision reaches the floor | Writes stay held, reads work | The move stops before AllowWrites. Abort before Switch, or go back after |
| Check names a changed key | Writes stay held, reads work | Investigate, then go back |
| CockroachDB runs unlicensed past its grace period | Throttled requests | License it before then, or go back |
| The burst after AllowWrites, or the relists after going back, overload the servers | Slow requests and quota timeouts for a few minutes | Bounded by production's watch counts, list sizes and controller backoff |
| A problem after AllowWrites | Depends on the problem | Fix forward, or go back |

## Before the window

- etcd snapshots and CockroachDB backups, each with a tested restore.
- A licensed CockroachDB cluster on the version and settings the performance tests used, with the schema migrated, declared in Git.
- A copy and compare against live etcd that confirms how long they take on production's data and hardware.
- The API servers' flags, shutdown timing, probes and the destination Deployment in Git, in the order the operator's steps give.
- Clean rehearsals in the production-like environment, including going back and failure injection, then a Preflight-only run on staging, then staging.
- The runbook, tested in those rehearsals.

## Decisions

- Draining after the switch was chosen over cutting the old servers off, because reads stay up.
- Resource versions are kept, and CockroachDB starts at the floor, so preconditions keep working and no client misses an event.
- Watches resume across the switch, because one list per open watch at the switch is the largest load the move adds.
- Lease writes stay open, so leader election survives the move.
- The Lease handoff is timed by the Leases' own durations, with no operator setting, so it fits whatever leader-election timings clients use.
- Read-only mode is enforced in storage, so nothing that writes needs an exception.
- The copy happens inside the window, because Milo's data copies in well under the watch hold.
- A Job driving a `StorageMigration` resource, with gates an operator removes, was chosen over CI or a terminal, because every step is recorded and resumable and rehearsals run the same code.
- Servers follow a mode only with the migration flag, because nothing else needs it.
- Milo keeps no expiring keys in etcd, because read-only mode can't stop expiry.
- Going back raises etcd's revision ahead of the pause and mirrors into Milo's prefixes, so the other API servers on etcd stay up.
- Rehearsals in an environment built like production come before staging.

## Open questions

- How long going back can leave controllers catching up, and whether warming the etcd-backed servers' watch caches before Switch is worth building.
