// Package migration moves the API server's objects between etcd and
// CockroachDB, and checks that the two hold the same objects.
package migration

import (
	"context"
	"fmt"
	"iter"
	"maps"
	"path"
	"slices"
	"strings"

	"go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"

	"go.miloapis.com/milo/pkg/storage/cockroach"
)

// projectsPrefix is where etcd keeps each project's objects, under
// /projects/<name>/.
const projectsPrefix = "/projects/"

// readPage is how many keys one etcd read returns.
const readPage = 500

// An EtcdLayout is where the API server keeps its objects in etcd: shared
// resources under its --etcd-prefix, and each project's under
// /projects/<name>/. NewEtcdLayout builds one.
type EtcdLayout struct {
	shared string
}

// NewEtcdLayout returns the layout of an API server started with
// --etcd-prefix=sharedPrefix.
func NewEtcdLayout(sharedPrefix string) (EtcdLayout, error) {
	shared := path.Join("/", sharedPrefix) + "/"
	if shared == "//" || strings.HasPrefix(shared, projectsPrefix) || strings.HasPrefix(projectsPrefix, shared) {
		return EtcdLayout{}, fmt.Errorf("etcd prefix %q overlaps %s, where projects' objects are", sharedPrefix, projectsPrefix)
	}
	return EtcdLayout{shared: shared}, nil
}

// object returns the object an etcd key holds, keyed as the CockroachDB
// storage keys it: the project, and the key within it, which is what follows
// the project's etcd prefix.
func (l EtcdLayout) object(kv *mvccpb.KeyValue) (cockroach.Object, error) {
	key := string(kv.Key)
	var project, rest string
	switch {
	case strings.HasPrefix(key, l.shared):
		rest = key[len(l.shared):]
	case strings.HasPrefix(key, projectsPrefix):
		project, rest, _ = strings.Cut(key[len(projectsPrefix):], "/")
		if project == "" {
			rest = ""
		}
	}
	if rest == "" {
		return cockroach.Object{}, fmt.Errorf("etcd key %q holds no object of a project or the shared resources", key)
	}
	return cockroach.Object{Project: project, Key: "/" + rest, Revision: kv.ModRevision, Value: kv.Value}, nil
}

// etcdKey returns the etcd key an object has under the layout.
func (l EtcdLayout) etcdKey(o cockroach.Object) string {
	rest := strings.TrimPrefix(o.Key, "/")
	if o.Project == "" {
		return l.shared + rest
	}
	return projectsPrefix + o.Project + "/" + rest
}

// keys returns every key under the layout at rev, or the current revision
// when rev is 0: the shared resources', then the projects'. It leaves out the
// peer-endpoint leases each API server refreshes for itself, which hold no
// object to move.
func (l EtcdLayout) keys(ctx context.Context, kv clientv3.KV, rev int64, opts ...clientv3.OpOption) iter.Seq2[*mvccpb.KeyValue, error] {
	leases := l.shared + "peerserverleases/"
	return func(yield func(*mvccpb.KeyValue, error) bool) {
		for _, prefix := range []string{l.shared, projectsPrefix} {
			for key, err := range readPrefix(ctx, kv, prefix, rev, opts...) {
				if err != nil {
					yield(nil, err)
					return
				}
				if strings.HasPrefix(string(key.Key), leases) {
					continue
				}
				if !yield(key, nil) {
					return
				}
			}
		}
	}
}

// etcdChangesSinceCopy returns the keys under l, Leases aside, whose state in
// etcd now differs from the copy's, in order: written since the copy read
// them, added, or deleted. The copy keeps each object's etcd revision, so
// this reads etcd as it is now, and needs none of its history.
func etcdChangesSinceCopy(ctx context.Context, kv clientv3.KV, l EtcdLayout, copied iter.Seq2[cockroach.Object, error]) ([]string, error) {
	revisions := map[string]int64{}
	for o, err := range copied {
		if err != nil {
			return nil, err
		}
		if !isLease(o.Key) {
			revisions[l.etcdKey(o)] = o.Revision
		}
	}
	var changed []string
	for key, err := range l.keys(ctx, kv, 0, clientv3.WithKeysOnly()) {
		if err != nil {
			return nil, err
		}
		if o, err := l.object(key); err == nil && isLease(o.Key) {
			continue
		}
		k := string(key.Key)
		if rev, ok := revisions[k]; !ok || rev != key.ModRevision {
			changed = append(changed, k)
		}
		delete(revisions, k)
	}
	changed = append(changed, slices.Collect(maps.Keys(revisions))...)
	slices.Sort(changed)
	return changed, nil
}

// EtcdIdentity names the etcd cluster c reaches by its cluster ID, and where
// in it the layout keeps the shared resources.
func EtcdIdentity(ctx context.Context, c *clientv3.Client, l EtcdLayout) (string, error) {
	resp, err := c.MemberList(ctx)
	if err != nil {
		return "", fmt.Errorf("read etcd's cluster ID: %w", err)
	}
	return fmt.Sprintf("etcd:%016x%s", resp.Header.ClusterId, l.shared), nil
}

// checkEtcd fails unless c reaches the etcd want names, as EtcdIdentity
// names it.
func checkEtcd(ctx context.Context, c *clientv3.Client, l EtcdLayout, want string) error {
	id, err := EtcdIdentity(ctx, c, l)
	if err != nil {
		return err
	}
	if id != want {
		return needsOperator("etcd is %s, not %s", id, want)
	}
	return nil
}

// EtcdRevision returns etcd's current revision.
func EtcdRevision(ctx context.Context, kv clientv3.KV) (int64, error) {
	resp, err := kv.Get(ctx, projectsPrefix, clientv3.WithCountOnly())
	if err != nil {
		return 0, fmt.Errorf("read etcd's revision: %w", err)
	}
	return resp.Header.Revision, nil
}

// ReadEtcd returns the objects under the layout as they were at etcd revision
// rev: the shared resources, then the projects'. It fails on a key attached to
// a lease, which etcd deletes when the lease expires, even while the API
// servers reject writes.
func ReadEtcd(ctx context.Context, kv clientv3.KV, l EtcdLayout, rev int64) iter.Seq2[cockroach.Object, error] {
	return func(yield func(cockroach.Object, error) bool) {
		for key, err := range l.keys(ctx, kv, rev) {
			if err != nil {
				yield(cockroach.Object{}, err)
				return
			}
			if key.Lease != 0 {
				yield(cockroach.Object{}, fmt.Errorf("etcd key %q is attached to lease %x", key.Key, key.Lease))
				return
			}
			o, err := l.object(key)
			if !yield(o, err) || err != nil {
				return
			}
		}
	}
}

// readPrefix returns every key under prefix at rev, or the current revision
// when rev is 0, in key order, a page at a time.
func readPrefix(ctx context.Context, kv clientv3.KV, prefix string, rev int64, opts ...clientv3.OpOption) iter.Seq2[*mvccpb.KeyValue, error] {
	return func(yield func(*mvccpb.KeyValue, error) bool) {
		end := clientv3.GetPrefixRangeEnd(prefix)
		for from := prefix; ; {
			resp, err := kv.Get(ctx, from, append([]clientv3.OpOption{clientv3.WithRange(end), clientv3.WithRev(rev), clientv3.WithLimit(readPage)}, opts...)...)
			if err != nil {
				yield(nil, fmt.Errorf("read etcd keys under %q at revision %d: %w", prefix, rev, err))
				return
			}
			for _, key := range resp.Kvs {
				if !yield(key, nil) {
					return
				}
			}
			if !resp.More || len(resp.Kvs) == 0 {
				return
			}
			from = string(resp.Kvs[len(resp.Kvs)-1].Key) + "\x00"
		}
	}
}
