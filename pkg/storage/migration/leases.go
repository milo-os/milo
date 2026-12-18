package migration

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"go.etcd.io/etcd/api/v3/mvccpb"
	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	clientv3 "go.etcd.io/etcd/client/v3"
	coordinationv1 "k8s.io/api/coordination/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/klog/v2"

	"go.miloapis.com/milo/pkg/storage/cockroach"
)

// Leases are the one resource API servers accept writes to while a move holds
// the rest, so leader election keeps working. The copy takes them as they were
// at the freeze. Switch syncs them while the source's servers still renew
// them, then, once neither side accepts Lease writes, writes only what changed
// since, so leaders go without renewals for as short a time as it can. An
// abort that comes after syncs them back.

// LeaseCut is what a sync of Leases left the destination holding: the
// source's Leases, and, read from etcd, the revision it read them at. It also
// holds CockroachDB's projects, so reads during the handoff seek to them
// rather than read the whole table. While writes other than to Leases are
// held, no project gains its first object: a Lease needs its namespace.
type LeaseCut struct {
	leases   []cockroach.Object
	rev      int64
	projects []string
}

// errCutGone says the source no longer has the history since a LeaseCut, so
// the handoff has to start over.
var errCutGone = errors.New("etcd compacted past the revision the Leases were synced at")

// defaultLeaseDuration is client-go leader election's usual Lease duration.
const defaultLeaseDuration = 15 * time.Second

// handoffBudget is how long the handoff may leave Leases without renewals: a
// third of the shortest duration of a Lease someone held when the Leases were
// read, at most defaultLeaseDuration's. Leader election's defaults, a 15s
// duration and a 10s renew deadline with a renewal every 2s, leave a leader
// that much. A Lease first taken after the read doesn't count.
func handoffBudget(leases []cockroach.Object, read time.Time) time.Duration {
	shortest := time.Duration(0)
	for _, o := range leases {
		lease := &coordinationv1.Lease{}
		if _, _, err := scheme.Codecs.UniversalDeserializer().Decode(o.Value, nil, lease); err != nil {
			klog.InfoS("Leaving a Lease that doesn't decode out of the handoff's deadline", "project", o.Project, "key", o.Key, "err", err)
			continue
		}
		spec := lease.Spec
		if spec.HolderIdentity == nil || *spec.HolderIdentity == "" || spec.LeaseDurationSeconds == nil || spec.RenewTime == nil {
			continue
		}
		duration := time.Duration(*spec.LeaseDurationSeconds) * time.Second
		if spec.RenewTime.Add(duration).Before(read) {
			continue
		}
		if shortest == 0 || duration < shortest {
			shortest = duration
		}
	}
	if shortest == 0 || shortest > defaultLeaseDuration {
		shortest = defaultLeaseDuration
	}
	return shortest / 3
}

// readEtcdLeases returns the Leases under the layout, as of the revision it
// returns.
func readEtcdLeases(ctx context.Context, kv clientv3.KV, l EtcdLayout) ([]cockroach.Object, int64, error) {
	rev, err := EtcdRevision(ctx, kv)
	if err != nil {
		return nil, 0, err
	}
	var keys []string
	for key, err := range l.keys(ctx, kv, rev, clientv3.WithKeysOnly()) {
		if err != nil {
			return nil, 0, err
		}
		if o, err := l.object(key); err == nil && isLease(o.Key) {
			keys = append(keys, string(key.Key))
		}
	}
	kvs, err := readEtcdKeys(ctx, kv, keys, rev)
	if err != nil {
		return nil, 0, err
	}
	var leases []cockroach.Object
	for _, kv := range kvs {
		if o, err := l.object(kv); err == nil {
			leases = append(leases, o)
		}
	}
	return leases, rev, nil
}

// readEtcdKeys returns the keys that exist, as of rev, or now when rev is 0,
// reading as many in one request as etcd takes.
func readEtcdKeys(ctx context.Context, kv clientv3.KV, keys []string, rev int64) ([]*mvccpb.KeyValue, error) {
	var kvs []*mvccpb.KeyValue
	for len(keys) > 0 {
		n := min(len(keys), writeBatch)
		ops := make([]clientv3.Op, n)
		for i, key := range keys[:n] {
			ops[i] = clientv3.OpGet(key, clientv3.WithRev(rev))
		}
		resp, err := kv.Txn(ctx).Then(ops...).Commit()
		if err != nil {
			return nil, fmt.Errorf("read Leases from etcd: %w", err)
		}
		for _, r := range resp.Responses {
			kvs = append(kvs, r.GetResponseRange().Kvs...)
		}
		keys = keys[n:]
	}
	return kvs, nil
}

// etcdLeaseChanges returns the Leases under the layout that changed after
// rev, each as it is now, with a nil value once deleted. It watches from rev,
// so it reads only the changes, and fails with errCutGone once etcd compacted
// past rev.
func etcdLeaseChanges(ctx context.Context, c *clientv3.Client, l EtcdLayout, rev int64) (map[objectID][]byte, error) {
	head, err := EtcdRevision(ctx, c)
	if err != nil {
		return nil, err
	}
	changes := map[objectID][]byte{}
	if head <= rev {
		return changes, nil
	}
	peers := l.shared + "peerserverleases/"
	for _, prefix := range []string{l.shared, projectsPrefix} {
		err := watchUntil(ctx, c, prefix, rev, head, func(ev *clientv3.Event) {
			if strings.HasPrefix(string(ev.Kv.Key), peers) {
				return
			}
			o, err := l.object(ev.Kv)
			if err != nil || !isLease(o.Key) {
				return
			}
			id := objectID{o.Project, o.Key}
			if ev.Type == clientv3.EventTypeDelete {
				changes[id] = nil
			} else {
				changes[id] = ev.Kv.Value
			}
		})
		if err != nil {
			return nil, err
		}
	}
	return changes, nil
}

// watchUntil passes each change under prefix after rev and up to head to
// each, in order. etcd tells a watch it has every change up to a revision only
// once asked and once the watch caught up, so it asks until that reaches head.
func watchUntil(ctx context.Context, c *clientv3.Client, prefix string, rev, head int64, each func(*clientv3.Event)) error {
	ctx, cancel := context.WithCancel(clientv3.WithRequireLeader(ctx))
	defer cancel()
	w := clientv3.NewWatcher(c)
	defer w.Close()
	changes := w.Watch(ctx, prefix, clientv3.WithPrefix(), clientv3.WithRev(rev+1))
	ask := time.NewTicker(50 * time.Millisecond)
	defer ask.Stop()
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("watch etcd's Leases under %q from revision %d: %w", prefix, rev+1, ctx.Err())
		case <-ask.C:
			if err := w.RequestProgress(ctx); err != nil {
				return fmt.Errorf("watch etcd's Leases under %q: %w", prefix, err)
			}
		case resp, ok := <-changes:
			if !ok {
				return fmt.Errorf("watch etcd's Leases under %q from revision %d: closed", prefix, rev+1)
			}
			if err := resp.Err(); errors.Is(err, rpctypes.ErrCompacted) {
				return errCutGone
			} else if err != nil {
				return fmt.Errorf("watch etcd's Leases under %q from revision %d: %w", prefix, rev+1, err)
			}
			for _, ev := range resp.Events {
				if ev.Kv.ModRevision <= head {
					each(ev)
				}
			}
			if resp.IsProgressNotify() && resp.Header.Revision >= head {
				return nil
			}
		}
	}
}

// applyLeaseChanges returns leases with changes made, and the changes as
// puts and deleted Leases.
func applyLeaseChanges(leases []cockroach.Object, changes map[objectID][]byte) (all, puts, deletes []cockroach.Object) {
	for _, o := range leases {
		if _, ok := changes[objectID{o.Project, o.Key}]; !ok {
			all = append(all, o)
		}
	}
	for id, value := range changes {
		o := cockroach.Object{Project: id.project, Key: id.key, Value: value}
		if value == nil {
			deletes = append(deletes, o)
			continue
		}
		all, puts = append(all, o), append(puts, o)
	}
	return all, puts, deletes
}

// readCockroachLeases returns the Leases in db, only those of projects when
// given.
func readCockroachLeases(ctx context.Context, db cockroach.Database, projects []string) ([]cockroach.Object, error) {
	return collect(cockroach.ReadLeases(ctx, db, projects))
}

// leaseChanges returns what makes to hold exactly from's Leases: the Leases
// to missing from it or holding another value, and the ones only to holds.
func leaseChanges(from, to []cockroach.Object) (puts, deletes []cockroach.Object) {
	have := map[objectID][]byte{}
	for _, o := range to {
		have[objectID{o.Project, o.Key}] = o.Value
	}
	for _, o := range from {
		id := objectID{o.Project, o.Key}
		if value, ok := have[id]; !ok || !bytes.Equal(value, o.Value) {
			puts = append(puts, o)
		}
		delete(have, id)
	}
	for _, o := range to {
		if _, ok := have[objectID{o.Project, o.Key}]; ok {
			deletes = append(deletes, o)
		}
	}
	return puts, deletes
}

// syncLeasesToCockroach makes db hold exactly leases, the
// way API servers write them, then reads them back.
func syncLeasesToCockroach(ctx context.Context, db cockroach.Database, leases []cockroach.Object) error {
	current, err := readCockroachLeases(ctx, db, nil)
	if err != nil {
		return err
	}
	puts, deletes := leaseChanges(leases, current)
	return writeCockroachLeases(ctx, db, nil, leases, puts, deletes)
}

// leaseWriters is how many projects' Leases a sync into CockroachDB writes
// at once.
const leaseWriters = 16

// writeCockroachLeases writes puts and deletes into db, each project's in one
// transaction, then checks db holds exactly leases. Given projects, it reads
// back only theirs and those of leases and the writes.
func writeCockroachLeases(ctx context.Context, db cockroach.Database, projects []string, leases, puts, deletes []cockroach.Object) error {
	putsIn, deletesIn, written := map[string][]cockroach.Object{}, map[string][]string{}, map[string]bool{}
	for _, o := range puts {
		putsIn[o.Project], written[o.Project] = append(putsIn[o.Project], o), true
	}
	for _, o := range deletes {
		deletesIn[o.Project], written[o.Project] = append(deletesIn[o.Project], o.Key), true
	}
	writes := make([]cockroach.ProjectWrite, 0, len(written))
	for project := range written {
		writes = append(writes, cockroach.ProjectWrite{Project: project, Puts: putsIn[project], Deletes: deletesIn[project]})
	}
	if err := cockroach.WriteProjects(ctx, db, writes, leaseWriters); err != nil {
		return fmt.Errorf("sync Leases into CockroachDB: %w", err)
	}
	if projects != nil {
		projects = slices.Concat(projects, slices.Collect(maps.Keys(written)))
		for _, o := range leases {
			projects = append(projects, o.Project)
		}
		slices.Sort(projects)
		projects = slices.Compact(projects)
	}
	synced, err := readCockroachLeases(ctx, db, projects)
	if err != nil {
		return err
	}
	return checkLeases(leases, synced, len(puts), len(deletes))
}

// syncLeasesToEtcd makes etcd hold exactly leases under the layout, each
// change at a new revision, then reads them back.
func syncLeasesToEtcd(ctx context.Context, kv clientv3.KV, l EtcdLayout, leases []cockroach.Object) error {
	current, _, err := readEtcdLeases(ctx, kv, l)
	if err != nil {
		return err
	}
	puts, deletes := leaseChanges(leases, current)
	if err := writeEtcdLeases(ctx, kv, l, puts, deletes); err != nil {
		return err
	}
	synced, _, err := readEtcdLeases(ctx, kv, l)
	if err != nil {
		return err
	}
	return checkLeases(leases, synced, len(puts), len(deletes))
}

// syncLeaseChangesToEtcd writes into etcd how leases differ from the cut's,
// then checks the Leases it wrote or deleted read back that way.
func syncLeaseChangesToEtcd(ctx context.Context, kv clientv3.KV, l EtcdLayout, cut LeaseCut, leases []cockroach.Object) error {
	puts, deletes := leaseChanges(leases, cut.leases)
	if err := writeEtcdLeases(ctx, kv, l, puts, deletes); err != nil {
		return err
	}
	keys := make([]string, 0, len(puts)+len(deletes))
	for _, o := range append(puts, deletes...) {
		keys = append(keys, l.etcdKey(o))
	}
	kvs, err := readEtcdKeys(ctx, kv, keys, 0)
	if err != nil {
		return err
	}
	var synced []cockroach.Object
	for _, kv := range kvs {
		if o, err := l.object(kv); err == nil {
			synced = append(synced, o)
		}
	}
	return checkLeases(puts, synced, len(puts), len(deletes))
}

// writeEtcdLeases writes puts and deletes into etcd, each change at a new
// revision.
func writeEtcdLeases(ctx context.Context, kv clientv3.KV, l EtcdLayout, puts, deletes []cockroach.Object) error {
	txns := txnBatcher{kv: kv}
	for _, o := range puts {
		if err := txns.put(ctx, l.etcdKey(o), o.Value); err != nil {
			return fmt.Errorf("sync Leases into etcd: %w", err)
		}
	}
	for _, o := range deletes {
		if err := txns.delete(ctx, l.etcdKey(o)); err != nil {
			return fmt.Errorf("sync Leases into etcd: %w", err)
		}
	}
	if err := txns.flush(ctx); err != nil {
		return fmt.Errorf("sync Leases into etcd: %w", err)
	}
	return nil
}

// checkLeases fails unless synced holds want's Leases by value.
func checkLeases(want, synced []cockroach.Object, puts, deletes int) error {
	_, diffs, err := compare(values(want), values(synced), false, isLease)
	if err != nil {
		return err
	}
	if len(diffs) > 0 {
		return needsOperator("after writing %d Leases and deleting %d, %d differ from the source's, such as %s", puts, deletes, len(diffs), diffs[0])
	}
	return nil
}
