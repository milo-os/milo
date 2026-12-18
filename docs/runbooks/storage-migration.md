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

## When a destination server goes away during Switch

Between the Lease handoff and the Service switch, only the destination's servers take Lease writes. Switch routes the Services to the destination servers still ready. If none is left, Switch waits, and leaders can't renew their Leases until a destination server is ready again. Setting `spec.abort` instead stops the destination's Lease writes, syncs the Leases back to the source and gives the source its writes back. A destination server whose metrics don't answer can't say it stopped its Lease writes, so the abort scales the destination to zero and syncs the Leases back once its pods are gone.

The Lease handoff itself has `--lease-handoff-timeout`, 5s by default. When the handoff takes longer, the source gets its Lease writes back and the move aborts.
