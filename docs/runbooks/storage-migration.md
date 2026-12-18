# Storage migration

A StorageMigration moves Milo's objects between etcd and CockroachDB, in either direction. One `milo cutover run` Job runs one StorageMigration from Preflight to Finish, or to an abort. `test/storage-cutover` rehearses the whole sequence in a kind cluster.

## What a move assumes

The cutover guards against failures of the storages, the servers and the Job itself. It doesn't guard against the changes below while a move runs, so the window's operator keeps to them.

- **One operator runs the move.** Only the cutover Job writes the StorageMigration's status, and the operator changes its spec only to remove a gate, retry a failed phase or set `spec.abort`.
- **The StorageMigration stays.** Nobody deletes it or makes another under its name while its Job runs. The Job exits with an error when that happens, and leaves both storages as they are.
- **Storage addresses don't change.** Nobody changes the CockroachDB DSN or the etcd endpoints of the API servers or of the Job during a move. A server reads which storage it reaches once, when it starts, and the cutover checks every server against the storages it recorded at the start of the move.
- **The cutover may change the listed Services and both Deployments.** Admission policies have to let it patch the Services' selectors and scale the Deployments. Preflight checks its RBAC, but not admission webhooks. When a webhook refuses before Switch records `ServicesMoved`, such as Start's scaling, the move aborts and the source takes writes again. When one refuses after it, the move can't go back: the operator fixes admission, and Switch finishes.
- **Gates are set before their phase starts.** A gate holds a phase that hasn't started, and doesn't stop one already running.
- **Timeouts stay as Preflight saw them.** Preflight sizes the revision buffer on CopyTimeout and StartTimeout, so raising either afterwards can let the source's revision outrun the buffer.
- **Nothing else writes to the destination.** Only the move's own servers and the cutover write to it. `milo cutover import` and `reset-cockroachdb` are for rehearsals, outside a move.
- **The shared etcd has room for the mirror.** Before a move back, the cutover checks the room for the revision raise and the largest object, but not the whole mirror. [Before a move back](#before-a-move-back) shows how to check.
- **No expiring objects appear before the freeze.** Preflight refuses a move back that finds an expiring object in CockroachDB, but checks only while writes still work. An expiring object created after Preflight lands in etcd without its expiry. [Before a move back](#before-a-move-back) shows how to check.

## The point of no return

The move can go back until Switch records the `ServicesMoved` condition as `True`. From then on clients may hold the destination's revisions, so an abort no longer applies, and a failure needs fixing for the move to finish. What the Services select doesn't tell: Switch records the condition before it patches them.

## Before a move back

Run these checks before a move from CockroachDB back to etcd, and again right before the window.

1. Check that the API servers forward Events. With the `EventsProxy` feature gate off, Milo stores Events itself with an expiry, and Preflight refuses every move back. The servers' `--feature-gates` flag has to include `EventsProxy=true`.
2. Count the objects that expire. The count has to be 0:

   ```sql
   SELECT count(*) FROM expirations AS e
     JOIN objects AS o ON o.project = e.project AND o.key = e.key AND o.rv = e.rv AND NOT o.deleted;
   ```

3. Estimate the mirror's size in bytes:

   ```sql
   SELECT sum(length(key) + length(value)) FROM objects WHERE NOT deleted;
   ```

4. Read each etcd member's database size with `etcdctl endpoint status --cluster -w table`. The copy first raises etcd's revision, which can grow the database up to the cutover's `--raise-max-db-size`, then writes the mirror. The larger of the largest member's `DB SIZE` and `--raise-max-db-size`, plus twice the mirror's size, has to stay under etcd's `--quota-backend-bytes`: etcd keeps the keys' earlier values until compaction, and the space they took until a defragmentation.

## The Lease handoff

Switch hands Lease writes to the destination in steps:

1. It copies the Leases to the destination while their holders still renew them.
2. It stops the source's Lease writes, and waits until every source server says it stopped them.
3. It writes to the destination only the Leases that changed since the copy, and lets the destination take Lease writes.
4. It waits until every ready destination server says it takes Lease writes, then records `ServicesMoved` and points the Services at them.

Leaders can't renew from step 2 until the Services move, since clients reach only the source's servers until then. Step 2 records a deadline in `status.leaseHandoffDeadline`: a third of the shortest duration of a Lease someone held at step 1, and at most 5s, a third of leader election's default 15s. Switch refuses to start a handoff when that is too short to see the source's Lease writes stop.

The deadline bounds how long Switch waits, not the freeze itself:

- Before step 3 ends, a handoff that runs past the deadline gives the source its Lease writes back, and Switch fails.
- After step 3, Switch commits as soon as the destination's servers say they take Lease writes, even past the deadline, since an abort copies every Lease back and ends the freeze later. Switch fails, and the move aborts, only when it would wait past the deadline for a destination server that isn't ready or doesn't answer.
- Leaders renew once the Services' endpoints reach their clients, which takes longer than the commit. The deadline doesn't cover that propagation.

A restarted cutover keeps the recorded deadline.

Each server reports the count of mode changes it follows, from the StorageMigration's `status.modeChange`, and the cutover takes a server's answer only once it answers the last change. A server slow to follow its mode can't stand in an answer to a change since undone. The hosting cluster needs the StorageMigration CRD of the build that runs the move: an older one prunes `status.modeChange`, and Preflight refuses the move, or `status.leaseHandoffDeadline`, and Switch refuses the handoff.

On CockroachDB's side, the copy before the freeze records which projects CockroachDB holds. During the freeze, the handoff reads only those projects' Leases and head rows, so its reads grow with the number of projects and Leases rather than with the store.

When the cutover restarts during the handoff, or etcd compacted the changes it needed, the source gets its Lease writes back and the handoff starts over. A cutover that restarts before Leases moved does this before it reaches either storage, so a destination that is down doesn't keep the source frozen. The next attempt waits until every source server takes Lease writes again, then 2s, leader election's default retry period, so leaders renew between two freezes.

The stop, each give-back, the final Lease sync and the step that records Leases moved each require the mode change their handoff started from. A cutover that finds another changed the modes exits, so one that lost its leadership can't give back Lease writes, sync Leases or record Leases moved for a handoff a newer cutover started. A stale cutover could still act between its last check and its write. Leader election's gap between the cutover's 3s renew deadline and its 5s Lease duration covers that window.

A reverse move whose cutover restarts after Leases moved, but before the Services moved, reads CockroachDB's highest revision by scanning the table, since the project list from step 1 is gone.

## Aborting after the handoff

Once Leases moved, an abort stops the destination's Lease writes, syncs every Lease back to the source and gives the source its writes back. When a destination server doesn't say it stopped its Lease writes within 5s, whether its metrics don't answer or it doesn't follow its mode, the abort scales the destination to zero, deletes its pods with a second's grace so a frozen server can't hold the abort up for its whole grace period, and syncs the Leases back once they're gone. The sync back has no deadline, since the source can't take Lease writes before it holds the destination's Leases. It copies every Lease, so with many Leases it can outlast their holders' renew deadlines.

## Failures to rehearse

The kind rehearsal runs whole moves on healthy servers. Before a production move, the rehearsal environment injects these and checks each outcome:

| Failure | Expected outcome |
|---|---|
| One source server's StorageMigration watch is delayed across a handoff retry | The handoff waits for that server to answer the last change |
| etcd compacts past the Lease copy before the final sync | The source gets its Lease writes back, and the handoff starts over |
| The cutover Job dies during the handoff while CockroachDB is unreachable | The new Job gives the source its Lease writes back |
| A destination server loses the hosting cluster but keeps serving metrics during an abort | The abort scales the destination to zero within 5s, then finishes |
| A destination server's metrics stop answering after Leases moved | Switch fails within the freeze's deadline, and the move aborts |
| The cutover Job is killed after Leases moved, before the Services moved | The new Job keeps the recorded deadline: it commits if the destination's servers take Lease writes, and aborts at the deadline otherwise |
| Two cutover pods overlap during a handoff | The superseded one exits, and the source never takes Lease writes alongside the destination |
| etcd compacts past the Lease copy, then the handoff retries | The source gets its Lease writes back, every source server takes them, 2s pass, then the handoff starts over |
| A Lease with a short duration is taken during the Lease copy | Measured: that Lease's holder may miss a renewal, and the deadline doesn't count it |
