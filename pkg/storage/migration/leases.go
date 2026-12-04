package migration

import (
	"bytes"
	"context"
	"fmt"
	"iter"
	"strings"

	clientv3 "go.etcd.io/etcd/client/v3"

	"go.miloapis.com/milo/pkg/storage/cockroach"
)

// Leases are the one resource API servers accept writes to while a move holds
// the rest, so leader election keeps working. The copy takes them as they were
// at the freeze, so Switch syncs them once neither side accepts Lease writes,
// and an abort that comes after syncs them back.

// isLease reports whether key, as CockroachDB storage keys objects, is a
// coordination.k8s.io Lease.
func isLease(key string) bool { return strings.HasPrefix(key, "/leases/") }

// readEtcdLeases returns the Leases under the layout.
func readEtcdLeases(ctx context.Context, kv clientv3.KV, l EtcdLayout) ([]cockroach.Object, error) {
	var leases []cockroach.Object
	for key, err := range l.keys(ctx, kv, 0, clientv3.WithKeysOnly()) {
		if err != nil {
			return nil, err
		}
		o, err := l.object(key)
		if err != nil || !isLease(o.Key) {
			continue
		}
		resp, err := kv.Get(ctx, string(key.Key))
		if err != nil {
			return nil, fmt.Errorf("read Lease %s from etcd: %w", key.Key, err)
		}
		for _, kv := range resp.Kvs {
			if o, err := l.object(kv); err == nil {
				leases = append(leases, o)
			}
		}
	}
	return leases, nil
}

// readCockroachLeases returns the Leases in the database at dsn.
func readCockroachLeases(ctx context.Context, dsn string) ([]cockroach.Object, error) {
	return collect(cockroach.ReadLeases(ctx, dsn))
}

func collect(objects iter.Seq2[cockroach.Object, error]) ([]cockroach.Object, error) {
	var out []cockroach.Object
	for o, err := range objects {
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, nil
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

// syncLeasesToCockroach makes the database at dsn hold exactly leases, the
// way API servers write them, then reads them back.
func syncLeasesToCockroach(ctx context.Context, dsn string, leases []cockroach.Object) error {
	current, err := readCockroachLeases(ctx, dsn)
	if err != nil {
		return err
	}
	puts, deletes := leaseChanges(leases, current)
	putsIn, deletesIn, projects := map[string][]cockroach.Object{}, map[string][]string{}, map[string]bool{}
	for _, o := range puts {
		putsIn[o.Project], projects[o.Project] = append(putsIn[o.Project], o), true
	}
	for _, o := range deletes {
		deletesIn[o.Project], projects[o.Project] = append(deletesIn[o.Project], o.Key), true
	}
	for project := range projects {
		if err := cockroach.WriteObjects(ctx, dsn, project, putsIn[project], deletesIn[project]); err != nil {
			return fmt.Errorf("sync Leases into CockroachDB: %w", err)
		}
	}
	synced, err := readCockroachLeases(ctx, dsn)
	if err != nil {
		return err
	}
	return checkLeases(leases, synced, len(puts), len(deletes))
}

// syncLeasesToEtcd makes etcd hold exactly leases under the layout, each
// change at a new revision, then reads them back.
func syncLeasesToEtcd(ctx context.Context, kv clientv3.KV, l EtcdLayout, leases []cockroach.Object) error {
	current, err := readEtcdLeases(ctx, kv, l)
	if err != nil {
		return err
	}
	puts, deletes := leaseChanges(leases, current)
	var ops []clientv3.Op
	for _, o := range puts {
		ops = append(ops, clientv3.OpPut(l.etcdKey(o), string(o.Value)))
	}
	for _, o := range deletes {
		ops = append(ops, clientv3.OpDelete(l.etcdKey(o)))
	}
	for len(ops) > 0 {
		n := min(len(ops), writeBatch)
		if _, err := kv.Txn(ctx).Then(ops[:n]...).Commit(); err != nil {
			return fmt.Errorf("sync Leases into etcd: %w", err)
		}
		ops = ops[n:]
	}
	synced, err := readEtcdLeases(ctx, kv, l)
	if err != nil {
		return err
	}
	return checkLeases(leases, synced, len(puts), len(deletes))
}

// checkLeases fails unless synced holds want's Leases by value.
func checkLeases(want, synced []cockroach.Object, puts, deletes int) error {
	_, diffs, err := compare(slicesSeq(want), slicesSeq(synced), false, isLease)
	if err != nil {
		return err
	}
	if len(diffs) > 0 {
		return needsOperator("after writing %d Leases and deleting %d, %d differ from the source's, such as %s", puts, deletes, len(diffs), diffs[0])
	}
	return nil
}

func slicesSeq(objects []cockroach.Object) iter.Seq2[cockroach.Object, error] {
	return func(yield func(cockroach.Object, error) bool) {
		for _, o := range objects {
			if !yield(o, nil) {
				return
			}
		}
	}
}
