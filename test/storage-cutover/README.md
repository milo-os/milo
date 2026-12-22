# Storage cutover test

This test moves a Milo in a local kind cluster from etcd to CockroachDB and back with `milo cutover`, the way a production move runs: a `StorageMigration` resource, the `milo cutover run` Job, and API servers that follow the resource's read-only mode. A probe pod writes and reads through the Service the whole time, so the test can check that reads never fail and measure how long writes pause. A leader pod holds a Lease with client-go's leader election over one long-lived connection, as Milo's controllers do, and exits if it loses the Lease.

It needs `go`, `docker`, `kind` and `kubectl`. It builds Milo for your machine's architecture into a small image instead of using the repository's Dockerfile, which is much faster. It isn't a Chainsaw test, so `task test:end-to-end` doesn't run it.

## Run it

```sh
task test:storage-cutover
```

That runs every scenario in order on a cluster named `storage-cutover` and leaves the cluster up so you can look around. Delete it with `kind delete cluster --name storage-cutover`. Set `CUTOVER_KIND_CLUSTER` to use another name.

To run one scenario against a cluster in the right state, pass its name, such as `task test:storage-cutover -- back` after a forward move.

The setup copies production's shape where it matters to the move. Both Milo Deployments label their pods `app.kubernetes.io/name: milo-apiserver`, and differ in one more label: `part-of` on the etcd-backed servers, `instance` on the CockroachDB-backed ones. Two Services select the shared name, as `milo-apiserver` and `milo-apiserver-passthrough` do in production, and the move switches both. The cutover Job reads the servers' metrics with a client certificate. One of Milo's CRDs carries the labels Flux adds in production, so it differs from the copy embedded in Milo.

## Scenarios

The full run goes through these in order:

1. **forward:** moves from etcd to CockroachDB, and compacts etcd past the freeze while the move waits at the `Switch` gate, as the source's servers do every five minutes.
2. **back:** raises etcd's revision ahead of time with `milo cutover raise-revision`, then moves back to etcd behind a `Finish` gate, checks the Job waits at that gate, and checks `Finish` emptied CockroachDB, so the next move can import into it.
3. **abort:** starts a move to CockroachDB, stops it at the `Switch` gate, and aborts it with `spec.abort`.
4. **forward:** moves to CockroachDB again, which shows the abort left CockroachDB empty.
5. **back:** moves back again, which shows the first move back left no marker in etcd to stop it.

Each move runs a Job from the `etcd-backup` CronJob first, because a move needs a recent etcd backup. It then checks that the Job completes, the `StorageMigration` reaches `Ready` (or `Aborted`), both Services select the expected servers and the passthrough one has endpoints, writes are accepted afterwards, no probe read failed during the move, the probe's Lease never went 10 seconds, leader election's renew deadline, without a renewal, and the leader pod kept its Lease. The forward and back moves also create a Lease while writes are held, and check it still exists once the move is done. It prints the write pause and the longest gap between renewals the probe saw.

The test stops with `FAIL` at the first check that fails, and ends with `PASS` when all of them pass.

## What's where

- `run.sh` sets up the cluster, creates each move's `StorageMigration` and checks the results.
- `manifests.yaml` holds etcd, CockroachDB, both Milo Deployments, the Service, the RBAC, the backup CronJob, the probe and the leader pod.
- `leader/` is the leader pod's program.
- `job.yaml` is the `milo cutover run` Job, which `run.sh` starts for each move.
- `bin/storage-cutover/` holds the build, the certificates, the cluster's kubeconfig and each move's probe log. The test uses only that kubeconfig and never changes yours. A rerun keeps the certificates and the move the cluster is in, and doesn't apply `manifests.yaml` again, so delete the cluster after changing it.
