package cockroach

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"math/bits"
	"sync"
	"sync/atomic"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/storage"
	k8smetrics "k8s.io/component-base/metrics"
)

// ObjectCacheLimits bounds the objects the object cache keeps.
type ObjectCacheLimits struct {
	// Size caps the cache's estimated heap, in bytes. Zero turns the cache
	// off; otherwise it is at least MinObjectCacheSize.
	Size int64
	// Entries caps the number of objects. Zero keeps the default of 100,000;
	// otherwise it is at least MinObjectCacheEntries.
	Entries int
	// IdleTimeout drops an object no read used for this long. Zero keeps the
	// default of 10 minutes; otherwise it is at least MinObjectCacheIdleTimeout.
	IdleTimeout time.Duration
}

// The smallest limits that leave the cache room to work.
const (
	MinObjectCacheSize        = 1 << 20
	MinObjectCacheEntries     = 100
	MinObjectCacheIdleTimeout = time.Second
)

func (l ObjectCacheLimits) validate() error {
	switch {
	case l.Size < 0 || l.Entries < 0 || l.IdleTimeout < 0:
		return errors.New("cockroach storage: object cache limits cannot be negative")
	case l.Size == 0:
		return nil
	case l.Size < MinObjectCacheSize:
		return fmt.Errorf("cockroach storage: the object cache size must be 0 or at least %d bytes, got %d", MinObjectCacheSize, l.Size)
	case l.Entries != 0 && l.Entries < MinObjectCacheEntries:
		return fmt.Errorf("cockroach storage: the object cache must be allowed 0 or at least %d entries, got %d", MinObjectCacheEntries, l.Entries)
	case l.IdleTimeout != 0 && l.IdleTimeout < MinObjectCacheIdleTimeout:
		return fmt.Errorf("cockroach storage: the object cache idle timeout must be 0 or at least %s, got %s", MinObjectCacheIdleTimeout, l.IdleTimeout)
	}
	return nil
}

const (
	// The cache evicts from the high watermark of either limit down to the low
	// one, rather than one object per write once full.
	highWatermark, lowWatermark = 0.9, 0.8
	// A new object waits in probation until a second read, so a large list
	// read once can't evict the objects other reads keep using. Probation
	// gives up its oldest objects first once it holds this share of the
	// cache.
	probationShare = 0.25
	// maxObjectShare keeps any one object to a small share of the cache.
	maxObjectShare = 1.0 / 16
	// removeBatch caps the objects one hold of the lock removes, so reads
	// wait for at most one batch.
	removeBatch = 1000
)

// objectCache keeps the custom resources reads decoded, so another read of the
// same revision copies the object instead of decoding it. Every store shares
// it. An object is never stale: a store's key at a revision only ever holds
// one object, so objects only leave the cache to keep it within its limits.
//
// A hit skips the storage transformer, as the upstream watch cache does, so a
// cached object stays readable after the key that encrypted it is removed.
type objectCache struct {
	limits    ObjectCacheLimits
	stores    atomic.Uint64
	evictions struct{ full, idle, replaced, gone k8smetrics.CounterMetric }

	mu        sync.Mutex
	entries   map[objectKey]*list.Element
	probation list.List // of *cachedObject, newest first
	main      list.List // of *cachedObject, most recently read first
	bytes     int64
	probBytes int64
}

// objectKey names a row in one store. Revisions count per project, and a store
// serves one project, one resource and one version, so the store keeps two
// projects' objects apart.
type objectKey struct {
	store uint64
	key   string
}

type cachedObject struct {
	objectKey
	owner     *storeCache
	rev       int64
	obj       *unstructured.Unstructured
	size      int64
	read      time.Time
	probation bool
}

func newObjectCache(l ObjectCacheLimits) *objectCache {
	if l.Entries == 0 {
		l.Entries = 100_000
	}
	if l.IdleTimeout == 0 {
		l.IdleTimeout = 10 * time.Minute
	}
	c := &objectCache{limits: l, entries: map[objectKey]*list.Element{}}
	c.evictions.full = objectCacheEvictions.WithLabelValues("full")
	c.evictions.idle = objectCacheEvictions.WithLabelValues("idle")
	c.evictions.replaced = objectCacheEvictions.WithLabelValues("replaced")
	c.evictions.gone = objectCacheEvictions.WithLabelValues("store gone")
	return c
}

// storeCache is one store's view of the cache.
type storeCache struct {
	c         *objectCache
	id        uint64
	hit, miss k8smetrics.CounterMetric
	keys      map[string]struct{} // the store's cached keys, under c.mu
	gone      bool                // under c.mu
}

func newStoreCache(c *objectCache, gr schema.GroupResource) *storeCache {
	return &storeCache{
		c:    c,
		id:   c.stores.Add(1),
		hit:  objectCacheLookups.WithLabelValues(gr.Group, gr.Resource, "hit"),
		miss: objectCacheLookups.WithLabelValues(gr.Group, gr.Resource, "miss"),
		keys: map[string]struct{}{},
	}
}

// drop removes the store's objects, once the store is gone, a batch at a
// time.
func (s *storeCache) drop() {
	c := s.c
	c.mu.Lock()
	s.gone = true
	c.mu.Unlock()
	for more := true; more; {
		c.mu.Lock()
		n := 0
		for key := range s.keys {
			if n == removeBatch {
				break
			}
			c.remove(c.entries[objectKey{s.id, key}], c.evictions.gone)
			n++
		}
		more = len(s.keys) > 0
		c.observe()
		c.mu.Unlock()
	}
}

// get returns key's object at rev, which the caller must not change.
func (s *storeCache) get(key string, rev int64) (*unstructured.Unstructured, bool) {
	c := s.c
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[objectKey{s.id, key}]
	if !ok {
		return nil, false
	}
	row := e.Value.(*cachedObject)
	now := time.Now()
	if row.rev != rev {
		return nil, false
	}
	if now.Sub(row.read) > c.limits.IdleTimeout {
		c.remove(e, c.evictions.idle)
		c.observe()
		return nil, false
	}
	row.read = now
	if row.probation {
		c.probation.Remove(e)
		c.probBytes -= row.size
		row.probation = false
		c.entries[row.objectKey] = c.main.PushFront(row)
	} else {
		c.main.MoveToFront(e)
	}
	return row.obj, true
}

// put keeps obj as key's object at rev, and reports whether it did. The
// cache owns a kept obj from then on.
func (s *storeCache) put(key string, rev int64, obj *unstructured.Unstructured) bool {
	c := s.c
	size := entrySize(key, obj)
	c.mu.Lock()
	defer c.mu.Unlock()
	if s.gone || float64(size) > float64(c.limits.Size)*maxObjectShare {
		return false
	}
	k := objectKey{s.id, key}
	if e, ok := c.entries[k]; ok {
		if e.Value.(*cachedObject).rev >= rev {
			return false
		}
		c.remove(e, c.evictions.replaced)
	}
	c.entries[k] = c.probation.PushFront(&cachedObject{objectKey: k, owner: s, rev: rev, obj: obj, size: size, read: time.Now(), probation: true})
	s.keys[key] = struct{}{}
	c.bytes += size
	c.probBytes += size
	if c.over(highWatermark) {
		// Later writes finish what one batch leaves.
		for n := 0; n < removeBatch && c.over(lowWatermark); n++ {
			c.remove(c.victim(), c.evictions.full)
		}
	}
	c.observe()
	return true
}

func (c *objectCache) over(mark float64) bool {
	return float64(c.bytes) > float64(c.limits.Size)*mark || float64(len(c.entries)) > float64(c.limits.Entries)*mark
}

// victim returns the object to evict: probation's oldest while probation
// holds more than its share, otherwise the least recently read.
func (c *objectCache) victim() *list.Element {
	if c.main.Len() == 0 || float64(c.probBytes) > float64(c.bytes)*probationShare {
		return c.probation.Back()
	}
	return c.main.Back()
}

// sweep drops the objects no read used for the idle time.
func (c *objectCache) sweep() {
	cutoff := time.Now().Add(-c.limits.IdleTimeout)
	for c.sweepIdle(cutoff) {
	}
}

// sweepIdle drops up to removeBatch objects last read before cutoff, and
// reports whether more may be left. Both lists keep their least recently
// read objects at the back.
func (c *objectCache) sweepIdle(cutoff time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	defer c.observe()
	n := 0
	for _, l := range []*list.List{&c.probation, &c.main} {
		for e := l.Back(); e != nil && e.Value.(*cachedObject).read.Before(cutoff); e = l.Back() {
			if n == removeBatch {
				return true
			}
			c.remove(e, c.evictions.idle)
			n++
		}
	}
	return false
}

// sweepEvery sweeps the cache until stop closes.
func (c *objectCache) sweepEvery(interval time.Duration, stop <-chan struct{}) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			c.sweep()
		}
	}
}

func (c *objectCache) remove(e *list.Element, reason k8smetrics.CounterMetric) {
	row := e.Value.(*cachedObject)
	if row.probation {
		c.probation.Remove(e)
		c.probBytes -= row.size
	} else {
		c.main.Remove(e)
	}
	delete(c.entries, row.objectKey)
	delete(row.owner.keys, row.key)
	c.bytes -= row.size
	reason.Inc()
}

func (c *objectCache) observe() {
	objectCacheBytes.Set(float64(c.bytes))
	objectCacheObjects.Set(float64(len(c.entries)))
}

// Heap costs of decoded JSON on 64-bit Go. A map grows in groups of eight
// slots of a 16-byte key and a 16-byte value, plus a control word, and keeps
// them at most 7/8 full.
const (
	mapHeader  = 48
	mapGroup   = 8 + 8*(16+16)
	sliceHead  = 24
	sliceSlot  = 16
	stringHead = 16
	boxedWord  = 8
)

// entryOverhead is the heap the cache itself spends per object: its entry,
// list element and map slots.
const entryOverhead = 224

// entrySize estimates the heap a cached object takes, the cache's own
// overhead included.
func entrySize(key string, obj *unstructured.Unstructured) int64 {
	return entryOverhead + int64(len(key)) + objectSize(obj.Object)
}

// objectSize estimates the heap obj holds, as decoded from JSON.
func objectSize(v any) int64 {
	switch v := v.(type) {
	case map[string]any:
		groups := 1
		if len(v) > 8 {
			slots := (len(v)*8 + 6) / 7
			groups = 1 << bits.Len(uint((slots+7)/8-1))
		}
		n := int64(mapHeader + groups*mapGroup)
		for k, e := range v {
			n += int64(len(k)) + objectSize(e)
		}
		return n
	case []any:
		n := int64(sliceHead + sliceSlot*len(v))
		for _, e := range v {
			n += objectSize(e)
		}
		return n
	case string:
		return stringHead + int64(len(v))
	case int64, float64:
		return boxedWord
	}
	return 0
}

// decodeShared returns key's object at rev, read in apiVersion. Unless the
// object cache has it, decode decodes the row into a new object. A cached
// object is shared, so the caller copies it before changing it or handing it
// out; an object the cache didn't keep is the caller's.
// Typed objects, which have no apiVersion here, and every object without a
// object cache decode into newObj's object.
//
// Callers pass the revision of the write that stored the row, so that the
// key and revision name one object.
func (s *store) decodeShared(key string, rev int64, apiVersion string, newObj func() runtime.Object, decode func(into runtime.Object) error) (obj runtime.Object, shared bool, err error) {
	if s.cache == nil || apiVersion == "" {
		obj := newObj()
		return obj, false, decode(obj)
	}
	if obj, ok := s.cache.get(key, rev); ok && obj.GetAPIVersion() == apiVersion {
		s.cache.hit.Inc()
		return obj, true, nil
	}
	s.cache.miss.Inc()
	fresh := &unstructured.Unstructured{Object: map[string]any{"apiVersion": apiVersion}}
	if err := decode(fresh); err != nil {
		return nil, false, err
	}
	return fresh, s.cache.put(key, rev, fresh), nil
}

// decodeInto decodes key's object at rev into out, as decodeShared does.
func (s *store) decodeInto(key string, rev int64, out runtime.Object, decode func(into runtime.Object) error) error {
	obj, shared, err := s.decodeShared(key, rev, objectVersion(out), func() runtime.Object { return out }, decode)
	if err != nil || obj == out {
		return err
	}
	content := obj.(*unstructured.Unstructured).Object
	if shared {
		content = runtime.DeepCopyJSON(content)
	}
	out.(*unstructured.Unstructured).Object = content
	return nil
}

// objectVersion returns an unstructured object's apiVersion, or "" for a typed
// one.
func objectVersion(obj runtime.Object) string {
	if u, ok := obj.(*unstructured.Unstructured); ok {
		return u.GetAPIVersion()
	}
	return ""
}

// decodeData decodes data, which a write at rev stored at key, into out.
func (s *store) decodeData(key string, rev int64, data []byte, out runtime.Object) error {
	return s.decodeInto(key, rev, out, func(into runtime.Object) error { return s.decoder.Decode(data, into, rev) })
}

// decodeStored decodes the value a write at rev stored at key into out.
func (s *store) decodeStored(ctx context.Context, key string, rev int64, value []byte, out runtime.Object) error {
	return s.decodeInto(key, rev, out, func(into runtime.Object) error { return s.decodeValue(ctx, key, rev, value, into) })
}

// decodeValue decodes a stored value without the object cache.
func (s *store) decodeValue(ctx context.Context, key string, rev int64, value []byte, into runtime.Object) error {
	data, _, err := s.transformer.TransformFromStorage(ctx, value, s.authData(key))
	if err != nil {
		if s.corrupt(err) {
			return err
		}
		return storage.NewInternalError(err)
	}
	return s.decoder.Decode(data, into, rev)
}
