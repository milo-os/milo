package migration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"sync/atomic"

	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	clientv3 "go.etcd.io/etcd/client/v3"
	"golang.org/x/sync/errgroup"
	"k8s.io/klog/v2"

	"go.miloapis.com/milo/pkg/storage/cockroach"
)

// Keys a move back to etcd writes, outside every API server's prefix.
const (
	// revisionKey is the key RaiseEtcdRevision writes to.
	revisionKey = "/milo-cutover/revision"
	// markerKey records a finished copy into etcd.
	markerKey = "/milo-cutover/import"
)

const (
	// writeBatch is how many keys one etcd transaction writes or deletes at
	// most, etcd's default --max-txn-ops.
	writeBatch = 128
	// etcdMaxRequestBytes is etcd's default --max-request-bytes, which one
	// transaction has to stay under.
	etcdMaxRequestBytes = 3 << 19
	// writeBatchBytes is how many bytes of keys and values one etcd
	// transaction carries before another starts, leaving room under
	// etcdMaxRequestBytes for an object that starts a batch.
	writeBatchBytes = 1 << 20
	// maxObjectBytes is the largest key and value etcd takes in one
	// request, with room for the request's own fields.
	maxObjectBytes = etcdMaxRequestBytes - 16<<10
)

// RaiseOptions tune RaiseEtcdRevision.
type RaiseOptions struct {
	// Workers is how many writes are in flight at once.
	Workers int
	// CompactEvery is how many revisions pass between compactions. Each
	// compaction keeps the last CompactEvery revisions of history, so other
	// API servers on etcd keep their recent history while the versions the
	// raise writes don't pile up.
	CompactEvery int64
	// MaxDBSize stops the raise, before it writes on, once any member's
	// database takes more bytes than this. etcd's quota counts the space its
	// database takes, freed pages included, not only what it holds. Zero
	// doesn't check.
	MaxDBSize int64
}

// RaiseEtcdRevision writes to a key outside every API server's prefix until
// etcd's revision reaches target. Each write moves the revision by one.
func RaiseEtcdRevision(ctx context.Context, c *clientv3.Client, target int64, o RaiseOptions) error {
	start, err := EtcdRevision(ctx, c)
	if err != nil || start >= target {
		return err
	}
	klog.InfoS("Raising etcd's revision", "from", start, "to", target, "workers", o.Workers)
	var reached atomic.Int64
	reached.Store(start)
	var nextCompaction atomic.Int64
	nextCompaction.Store(start + 2*o.CompactEvery)
	g, ctx := errgroup.WithContext(ctx)
	for range max(o.Workers, 1) {
		g.Go(func() error {
			for reached.Load() < target {
				resp, err := c.Put(ctx, revisionKey, "")
				if err != nil {
					return fmt.Errorf("raise etcd's revision: %w", err)
				}
				rev := resp.Header.Revision
				for old := reached.Load(); rev > old && !reached.CompareAndSwap(old, rev); old = reached.Load() {
				}
				if next := nextCompaction.Load(); o.CompactEvery > 0 && rev >= next && nextCompaction.CompareAndSwap(next, next+o.CompactEvery) {
					if err := compact(ctx, c, rev-o.CompactEvery); err != nil {
						return err
					}
					if err := checkDBSize(ctx, c, o.MaxDBSize); err != nil {
						return err
					}
				}
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}
	klog.InfoS("Raised etcd's revision", "to", reached.Load())
	return nil
}

// compact compacts etcd at rev. A compaction already at or past rev, from an
// earlier attempt or another of etcd's users, leaves it as wanted.
func compact(ctx context.Context, c *clientv3.Client, rev int64) error {
	if _, err := c.Compact(ctx, rev); err != nil && !errors.Is(err, rpctypes.ErrCompacted) {
		return fmt.Errorf("compact etcd at revision %d: %w", rev, err)
	}
	return nil
}

// checkDBSize fails unless every etcd member's database takes at most max
// bytes. Zero doesn't check.
func checkDBSize(ctx context.Context, c *clientv3.Client, max int64) error {
	if max == 0 {
		return nil
	}
	for _, endpoint := range c.Endpoints() {
		status, err := c.Status(ctx, endpoint)
		if err != nil {
			return fmt.Errorf("read the status of etcd member %s: %w", endpoint, err)
		}
		if status.DbSize > max {
			return needsOperator("etcd member %s's database takes %d bytes, more than the %d the raise may fill; defragment it, then run again",
				endpoint, status.DbSize, max)
		}
	}
	return nil
}

// MirrorToEtcd makes etcd hold exactly objects under the layout: it writes
// every object, each with a new revision, and deletes every other key under
// the layout. It returns how many objects it wrote.
func MirrorToEtcd(ctx context.Context, kv clientv3.KV, l EtcdLayout, objects iter.Seq2[cockroach.Object, error]) (int, error) {
	leftover := map[string]bool{}
	for key, err := range l.keys(ctx, kv, 0, clientv3.WithKeysOnly()) {
		if err != nil {
			return 0, err
		}
		leftover[string(key.Key)] = true
	}
	txns := txnBatcher{kv: kv}
	written := 0
	for o, err := range objects {
		if err != nil {
			return written, err
		}
		key := l.etcdKey(o)
		delete(leftover, key)
		written++
		if err := txns.put(ctx, key, o.Value); err != nil {
			return written, fmt.Errorf("write objects to etcd: %w", err)
		}
	}
	for key := range leftover {
		if err := txns.delete(ctx, key); err != nil {
			return written, fmt.Errorf("delete keys from etcd: %w", err)
		}
	}
	if err := txns.flush(ctx); err != nil {
		return written, fmt.Errorf("write objects to etcd: %w", err)
	}
	klog.InfoS("Mirrored the objects into etcd", "written", written, "deleted", len(leftover))
	return written, nil
}

// txnBatcher writes to etcd in transactions within etcd's default limits on
// operations and bytes.
type txnBatcher struct {
	kv   clientv3.KV
	ops  []clientv3.Op
	size int
}

func (b *txnBatcher) put(ctx context.Context, key string, value []byte) error {
	return b.add(ctx, clientv3.OpPut(key, string(value)), len(key)+len(value))
}

func (b *txnBatcher) delete(ctx context.Context, key string) error {
	return b.add(ctx, clientv3.OpDelete(key), len(key))
}

func (b *txnBatcher) add(ctx context.Context, op clientv3.Op, bytes int) error {
	if len(b.ops) == writeBatch || b.size+bytes > writeBatchBytes {
		if err := b.flush(ctx); err != nil {
			return err
		}
	}
	b.ops, b.size = append(b.ops, op), b.size+bytes
	return nil
}

// flush writes what is batched.
func (b *txnBatcher) flush(ctx context.Context) error {
	if len(b.ops) == 0 {
		return nil
	}
	_, err := b.kv.Txn(ctx).Then(b.ops...).Commit()
	b.ops, b.size = b.ops[:0], 0
	return err
}

// etcdMarker records a finished copy into etcd: the floor, and etcd's
// revision once every object was written, which no key under the layout may
// pass until the servers on etcd allow writes.
type etcdMarker struct {
	Floor          int64 `json:"floor"`
	MirrorRevision int64 `json:"mirrorRevision"`
	// By names the storage migration that wrote the marker.
	By string `json:"by,omitempty"`
}

func readMarker(ctx context.Context, kv clientv3.KV) (etcdMarker, bool, error) {
	resp, err := kv.Get(ctx, markerKey)
	if err != nil {
		return etcdMarker{}, false, fmt.Errorf("read the copy's marker from etcd: %w", err)
	}
	if len(resp.Kvs) == 0 {
		return etcdMarker{}, false, nil
	}
	var m etcdMarker
	if err := json.Unmarshal(resp.Kvs[0].Value, &m); err != nil {
		return etcdMarker{}, false, errors.Join(needsOperator("etcd key %s doesn't hold a copy's marker", markerKey), err)
	}
	return m, true, nil
}

// removeMarker removes the copy's marker from etcd, and reports whether there
// was one.
func removeMarker(ctx context.Context, kv clientv3.KV) (bool, error) {
	resp, err := kv.Delete(ctx, markerKey)
	if err != nil {
		return false, fmt.Errorf("remove the copy's marker from etcd: %w", err)
	}
	return resp.Deleted > 0, nil
}

func writeMarker(ctx context.Context, kv clientv3.KV, m etcdMarker) error {
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	_, err = kv.Put(ctx, markerKey, string(data))
	return err
}
