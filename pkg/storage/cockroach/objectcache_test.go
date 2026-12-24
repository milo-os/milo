package cockroach

import (
	"errors"
	"fmt"
	"math"
	goruntime "runtime"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/apiserver/pkg/apis/example"
	"k8s.io/apiserver/pkg/storage"
	storagetesting "k8s.io/apiserver/pkg/storage/testing"
	"k8s.io/component-base/metrics/testutil"
)

const widgetVersion = "example.com/v1"

func newWidget(name, color string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"color": color}}}
	u.SetAPIVersion(widgetVersion)
	u.SetKind("Widget")
	u.SetName(name)
	u.SetNamespace("ns")
	u.SetLabels(map[string]string{"color": color})
	return u
}

func emptyWidget() runtime.Object {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion(widgetVersion)
	u.SetKind("Widget")
	return u
}

// widgetConfig is a custom resource's store, which the object cache serves.
func widgetConfig(project string) Config {
	return Config{
		Project:        project,
		ResourcePrefix: "/widgets/",
		GroupResource:  schema.GroupResource{Group: "example.com", Resource: "widgets"},
		Codec:          unstructured.UnstructuredJSONScheme,
		Transformer:    storagetesting.NewPrefixTransformer([]byte("test!"), false),
		NewFunc:        emptyWidget,
	}
}

func caching(s *store, c *objectCache) *store {
	s.cache = newStoreCache(c, s.groupResource)
	return s
}

func widgetAttrs(obj runtime.Object) (labels.Set, fields.Set, error) {
	u := obj.(*unstructured.Unstructured)
	return u.GetLabels(), fields.Set{"metadata.name": u.GetName()}, nil
}

func color(obj runtime.Object) string {
	c, _, _ := unstructured.NestedString(obj.(*unstructured.Unstructured).Object, "spec", "color")
	return c
}

func emptyPod() runtime.Object { return &example.Pod{} }

// heapGrowth returns how much live heap allocate leaves behind.
func heapGrowth(allocate func()) int64 {
	var before, after goruntime.MemStats
	goruntime.GC()
	goruntime.ReadMemStats(&before)
	allocate()
	goruntime.GC()
	goruntime.ReadMemStats(&after)
	return int64(after.HeapAlloc) - int64(before.HeapAlloc)
}

func roomy() *objectCache { return newObjectCache(ObjectCacheLimits{Size: 1 << 30}) }

// widgetRow stores w as the store would, at rev.
func widgetRow(t *testing.T, s *store, w *unstructured.Unstructured, rev int64) row {
	t.Helper()
	data, err := runtime.Encode(s.codec, w)
	require.NoError(t, err)
	key := "/widgets/ns/" + w.GetName()
	data, err = s.transformer.TransformToStorage(t.Context(), data, s.authData(key))
	require.NoError(t, err)
	return row{key: key, rev: rev, value: data}
}

func decodeWidget(t *testing.T, s *store, r row) runtime.Object {
	t.Helper()
	out := emptyWidget()
	require.NoError(t, s.decodeInto(r.key, r.rev, out, func(into runtime.Object) error { return s.decodeListItem(t.Context(), r, into) }))
	return out
}

func widgetStore(t *testing.T, project string, c *objectCache) *store {
	t.Helper()
	s, err := newStore(&Backend{}, widgetConfig(project))
	require.NoError(t, err)
	return caching(s, c)
}

// Revisions count per project, so two projects can hold the same key at the
// same revision.
func TestObjectCacheKeepsProjectsApart(t *testing.T) {
	c := roomy()
	a, b := widgetStore(t, "a", c), widgetStore(t, "b", c)
	ra, rb := widgetRow(t, a, newWidget("w", "red"), 5), widgetRow(t, b, newWidget("w", "blue"), 5)
	for range 2 {
		require.Equal(t, "red", color(decodeWidget(t, a, ra)))
		require.Equal(t, "blue", color(decodeWidget(t, b, rb)))
	}
	require.Len(t, c.entries, 2)
}

func TestObjectCacheHitsOnlyTheSameRevision(t *testing.T) {
	s := widgetStore(t, "p", roomy())
	decodeWidget(t, s, widgetRow(t, s, newWidget("w", "red"), 5))
	hits, err := testutil.GetCounterMetricValue(s.cache.hit)
	require.NoError(t, err)
	require.Equal(t, "red", color(decodeWidget(t, s, widgetRow(t, s, newWidget("w", "red"), 5))))
	require.Equal(t, "blue", color(decodeWidget(t, s, widgetRow(t, s, newWidget("w", "blue"), 6))))
	require.Equal(t, "blue", color(decodeWidget(t, s, widgetRow(t, s, newWidget("w", "blue"), 6))))
	after, err := testutil.GetCounterMetricValue(s.cache.hit)
	require.NoError(t, err)
	require.Equal(t, hits+2, after)
	require.Len(t, s.cache.c.entries, 1, "a later revision replaces the earlier one")

	decodeWidget(t, s, widgetRow(t, s, newWidget("w", "red"), 5))
	require.Equal(t, int64(6), s.cache.c.entries[objectKey{s.cache.id, "/widgets/ns/w"}].Value.(*cachedObject).rev, "an earlier revision doesn't replace a later one")
}

func TestObjectCacheSkipsFailedDecodes(t *testing.T) {
	s := widgetStore(t, "p", roomy())
	calls := 0
	for range 2 {
		err := s.decodeInto("/widgets/ns/w", 5, emptyWidget(), func(runtime.Object) error {
			calls++
			return errors.New("corrupt")
		})
		require.Error(t, err)
	}
	require.Equal(t, 2, calls)
	require.Empty(t, s.cache.c.entries)
}

// Typed objects decode as before, into the caller's object.
func TestObjectCacheSkipsTypedObjects(t *testing.T) {
	s, err := newStore(&Backend{}, testConfig("p"))
	require.NoError(t, err)
	caching(s, roomy())
	r := podRows(t, s, "a")[0]
	out := emptyPod()
	require.NoError(t, s.decodeInto(r.key, r.rev, out, func(into runtime.Object) error { return s.decodeListItem(t.Context(), r, into) }))
	require.Equal(t, "a", out.(interface{ GetName() string }).GetName())
	require.Empty(t, s.cache.c.entries)
}

// fill puts n objects of the same size in a new store's rows, named from
// prefix, and returns the store.
func fill(c *objectCache, prefix string, n int) *storeCache {
	s := newStoreCache(c, schema.GroupResource{Resource: "widgets"})
	for i := range n {
		s.put(fmt.Sprintf("%s-%03d", prefix, i), 2, newWidget("w", "red"))
	}
	return s
}

// widgetSize is the size of an object fill puts.
func widgetSize() int64 { return entrySize("w-000", newWidget("w", "red")) }

func TestObjectCacheEvictsToTheLowWatermark(t *testing.T) {
	for name, limits := range map[string]ObjectCacheLimits{
		"bytes":   {Size: 100 * widgetSize(), Entries: 1 << 20},
		"objects": {Size: 1 << 30, Entries: 100},
	} {
		t.Run(name, func(t *testing.T) {
			c := newObjectCache(limits)
			fill(c, "w", 90)
			require.Len(t, c.entries, 90, "up to the high watermark")
			fill(c, "x", 1)
			require.Len(t, c.entries, 80, "past it, down to the low watermark")
			require.LessOrEqual(t, c.bytes, limits.Size)
		})
	}
}

// One write evicts at most a batch, and later writes go on from there.
func TestObjectCacheEvictsABatchPerWrite(t *testing.T) {
	const entries = 20 * removeBatch
	c := newObjectCache(ObjectCacheLimits{Size: 1 << 40, Entries: entries})
	s := fill(c, "w", entries*9/10)
	s.put("x", 2, newWidget("w", "red"))
	require.Len(t, c.entries, entries*9/10+1-removeBatch)
}

// A list that reads many objects once doesn't evict the objects reads keep
// coming back to.
func TestObjectCacheResistsScans(t *testing.T) {
	c := newObjectCache(ObjectCacheLimits{Size: 1 << 30, Entries: 100})
	hot := fill(c, "hot", 20)
	for i := range 20 {
		_, ok := hot.get(fmt.Sprintf("hot-%03d", i), 2)
		require.True(t, ok)
	}
	fill(c, "scan", 500)
	for i := range 20 {
		_, ok := hot.get(fmt.Sprintf("hot-%03d", i), 2)
		require.True(t, ok, "hot-%03d", i)
	}
}

func TestObjectCacheSkipsLargeObjects(t *testing.T) {
	c := newObjectCache(ObjectCacheLimits{Size: 10 * widgetSize()})
	fill(c, "w", 1)
	require.Empty(t, c.entries)
}

func TestObjectCacheDropsIdleObjects(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newObjectCache(ObjectCacheLimits{Size: 1 << 30, IdleTimeout: time.Minute})
		s := fill(c, "w", 2)
		time.Sleep(50 * time.Second)
		_, ok := s.get("w-000", 2)
		require.True(t, ok)
		time.Sleep(20 * time.Second)
		_, ok = s.get("w-001", 2)
		require.False(t, ok, "unread for over a minute")
		c.sweep()
		require.Len(t, c.entries, 1, "w-000 was read 20s ago")
		time.Sleep(time.Minute)
		c.sweep()
		require.Empty(t, c.entries)
		require.Zero(t, c.bytes)
	})
}

// objectSize stays within a fifth of the heap a decoded object really takes.
func TestObjectSizeTracksTheHeap(t *testing.T) {
	data := []byte(`{"apiVersion":"example.com/v1","kind":"Widget","metadata":{"name":"w","namespace":"ns","uid":"0b0e5b8c-1f5d-4a52-9a43-6cb2c0f6a1d2","resourceVersion":"12345","generation":3,"creationTimestamp":"2026-12-01T10:00:00Z","labels":{"a":"1","b":"2","c":"3"},"managedFields":[{"manager":"m","operation":"Apply","apiVersion":"example.com/v1","time":"2026-12-01T10:00:00Z","fieldsType":"FieldsV1","fieldsV1":{"f:spec":{"f:color":{},"f:size":{}}}}]},"spec":{"color":"red","size":3,"tags":["x","y","z"],"limits":[{"name":"cpu","value":"1"},{"name":"memory","value":"1Gi"}]},"status":{"phase":"Ready","conditions":[{"type":"Ready","status":"True","reason":"Done","message":"ok","lastTransitionTime":"2026-12-01T10:00:00Z"}]}}`)
	const n = 5000
	objs := make([]*unstructured.Unstructured, n)
	// Other tests' goroutines can allocate meanwhile, so the closest of a
	// few measurements counts.
	var heap, estimate int64
	for range 3 {
		heap = heapGrowth(func() {
			for i := range objs {
				obj, _, err := unstructured.UnstructuredJSONScheme.Decode(data, nil, nil)
				require.NoError(t, err)
				objs[i] = obj.(*unstructured.Unstructured)
			}
		}) / n
		estimate = objectSize(objs[0].Object)
		t.Logf("heap %d bytes per object, estimate %d", heap, estimate)
		if math.Abs(float64(heap-estimate)) <= float64(heap)/5 {
			return
		}
	}
	require.InDelta(t, heap, estimate, float64(heap)/5)
}

func TestObjectCacheConcurrentReads(t *testing.T) {
	c := newObjectCache(ObjectCacheLimits{Size: 40 * widgetSize()})
	s := widgetStore(t, "p", c)
	rows := make([]row, 50)
	for i := range rows {
		rows[i] = widgetRow(t, s, newWidget(fmt.Sprintf("w-%02d", i), "red"), int64(i+2))
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 20 {
				for _, r := range rows {
					out := emptyWidget()
					if err := s.decodeInto(r.key, r.rev, out, func(into runtime.Object) error { return s.decodeListItem(t.Context(), r, into) }); err != nil {
						t.Error(err)
						return
					}
					if color(out) != "red" {
						t.Errorf("%s is %s", r.key, color(out))
					}
					unstructured.SetNestedField(out.(*unstructured.Unstructured).Object, "changed", "spec", "color")
				}
			}
		})
	}
	wg.Wait()
}

// cachingWidgets is a custom resource's store in a project of its own, with a
// object cache.
func cachingWidgets(t *testing.T) (testStore, *objectCache) {
	t.Helper()
	_, s := testSetup(t, func(c *Config) {
		project := c.Project
		*c = widgetConfig(project)
	})
	c := roomy()
	caching(s.store, c)
	return s, c
}

// Gets, lists and updates each get their own copy of a cached object.
func TestObjectCacheHandsOutCopies(t *testing.T) {
	s, c := cachingWidgets(t)
	ctx := t.Context()
	key := "/widgets/ns/w"
	before, err := testutil.GetCounterMetricValue(s.cache.miss)
	require.NoError(t, err)
	require.NoError(t, s.Create(ctx, key, newWidget("w", "red"), emptyWidget(), 0))
	require.Len(t, c.entries, 1, "a write keeps the object it stored")

	got := emptyWidget()
	require.NoError(t, s.Get(ctx, key, storage.GetOptions{}, got))
	unstructured.SetNestedField(got.(*unstructured.Unstructured).Object, "changed", "spec", "color")

	list := &unstructured.UnstructuredList{}
	list.SetAPIVersion(widgetVersion)
	require.NoError(t, s.GetList(ctx, "/widgets/", storage.ListOptions{Recursive: true, Predicate: storage.Everything}, list))
	require.Len(t, list.Items, 1)
	require.Equal(t, "red", color(&list.Items[0]))
	unstructured.SetNestedField(list.Items[0].Object, "changed", "spec", "color")

	err = s.GuaranteedUpdate(ctx, key, emptyWidget(), false, nil, func(existing runtime.Object, _ storage.ResponseMeta) (runtime.Object, *uint64, error) {
		require.Equal(t, "red", color(existing))
		unstructured.SetNestedField(existing.(*unstructured.Unstructured).Object, "changed", "spec", "color")
		return nil, nil, errors.New("no update")
	}, nil)
	require.Error(t, err)

	got = emptyWidget()
	require.NoError(t, s.Get(ctx, key, storage.GetOptions{}, got))
	require.Equal(t, "red", color(got))
	misses, err := testutil.GetCounterMetricValue(s.cache.miss)
	require.NoError(t, err)
	require.Equal(t, 1.0, misses-before, "only the create decodes; the gets, the list and the update's reads hit")
}

// An update that takes an object out of a watch's filter shows the watch the
// object as it was, which carries the update's revision. The updated object,
// at the same revision, is what later reads get.
func TestObjectCacheKeepsReplacedObjectsOut(t *testing.T) {
	s, _ := cachingWidgets(t)
	ctx := t.Context()
	key := "/widgets/ns/w"
	created := emptyWidget()
	require.NoError(t, s.Create(ctx, key, newWidget("w", "red"), created, 0))
	red := storage.SelectionPredicate{Label: labels.SelectorFromSet(labels.Set{"color": "red"}), GetAttrs: widgetAttrs}
	w, err := s.Watch(ctx, "/widgets/", storage.ListOptions{
		ResourceVersion: created.(*unstructured.Unstructured).GetResourceVersion(), Recursive: true, Predicate: red,
	})
	require.NoError(t, err)
	defer w.Stop()

	updated := emptyWidget()
	require.NoError(t, s.GuaranteedUpdate(ctx, key, updated, false, nil, func(runtime.Object, storage.ResponseMeta) (runtime.Object, *uint64, error) {
		return newWidget("w", "blue"), nil, nil
	}, nil))
	e := nextEvent(t, w)
	require.Equal(t, watch.Deleted, e.Type)
	require.Equal(t, "red", color(e.Object))
	require.Equal(t, updated.(*unstructured.Unstructured).GetResourceVersion(), e.Object.(*unstructured.Unstructured).GetResourceVersion())

	got := emptyWidget()
	require.NoError(t, s.Get(ctx, key, storage.GetOptions{}, got))
	require.Equal(t, "blue", color(got))
}

func TestObjectCacheLimits(t *testing.T) {
	for name, tc := range map[string]struct {
		limits ObjectCacheLimits
		ok     bool
	}{
		"off":                     {limits: ObjectCacheLimits{}, ok: true},
		"off ignores the rest":    {limits: ObjectCacheLimits{Entries: 1, IdleTimeout: time.Nanosecond}, ok: true},
		"defaults":                {limits: ObjectCacheLimits{Size: 512 << 20}, ok: true},
		"all set":                 {limits: ObjectCacheLimits{Size: 1 << 20, Entries: 100, IdleTimeout: time.Second}, ok: true},
		"a negative size":         {limits: ObjectCacheLimits{Size: -1}},
		"a tiny size":             {limits: ObjectCacheLimits{Size: 1}},
		"one entry":               {limits: ObjectCacheLimits{Size: 512 << 20, Entries: 1}},
		"a tiny idle timeout":     {limits: ObjectCacheLimits{Size: 512 << 20, IdleTimeout: 3}},
		"a negative idle timeout": {limits: ObjectCacheLimits{Size: 512 << 20, IdleTimeout: -time.Second}},
	} {
		t.Run(name, func(t *testing.T) {
			err := tc.limits.validate()
			if tc.ok {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

// A read in another version decodes the row again.
func TestObjectCacheMissesAnotherVersion(t *testing.T) {
	s := widgetStore(t, "p", roomy())
	r := widgetRow(t, s, newWidget("w", "red"), 5)
	decodes := 0
	decode := func(into runtime.Object) error {
		decodes++
		return s.decodeListItem(t.Context(), r, into)
	}
	_, _, err := s.decodeShared(r.key, r.rev, widgetVersion, emptyWidget, decode)
	require.NoError(t, err)
	_, shared, err := s.decodeShared(r.key, r.rev, widgetVersion, emptyWidget, decode)
	require.NoError(t, err)
	require.True(t, shared)
	require.Equal(t, 1, decodes)
	_, _, err = s.decodeShared(r.key, r.rev, "example.com/v2", emptyWidget, decode)
	require.NoError(t, err)
	require.Equal(t, 2, decodes, "the cached object is in another version")
}

// Each watch gets its own copy of an event's object.
func TestObjectCacheHandsWatchesCopies(t *testing.T) {
	s, _ := cachingWidgets(t)
	ctx := t.Context()
	key := "/widgets/ns/w"
	created := emptyWidget()
	require.NoError(t, s.Create(ctx, key, newWidget("w", "red"), created, 0))
	opts := storage.ListOptions{ResourceVersion: created.(*unstructured.Unstructured).GetResourceVersion(), Recursive: true, Predicate: storage.Everything}
	a, err := s.Watch(ctx, "/widgets/", opts)
	require.NoError(t, err)
	defer a.Stop()
	b, err := s.Watch(ctx, "/widgets/", opts)
	require.NoError(t, err)
	defer b.Stop()

	require.NoError(t, s.GuaranteedUpdate(ctx, key, emptyWidget(), false, nil, func(runtime.Object, storage.ResponseMeta) (runtime.Object, *uint64, error) {
		return newWidget("w", "blue"), nil, nil
	}, nil))
	ea := nextEvent(t, a)
	require.Equal(t, "blue", color(ea.Object))
	unstructured.SetNestedField(ea.Object.(*unstructured.Unstructured).Object, "changed", "spec", "color")
	require.Equal(t, "blue", color(nextEvent(t, b).Object))
	got := emptyWidget()
	require.NoError(t, s.Get(ctx, key, storage.GetOptions{}, got))
	require.Equal(t, "blue", color(got))
}

// An object the cache doesn't keep is the caller's, so it isn't copied.
func TestObjectCacheHandsOverObjectsItDoesNotKeep(t *testing.T) {
	s := widgetStore(t, "p", newObjectCache(ObjectCacheLimits{Size: 10 * widgetSize()}))
	r := widgetRow(t, s, newWidget("w", "red"), 5)
	for range 2 {
		obj, shared, err := s.decodeShared(r.key, r.rev, widgetVersion, emptyWidget, func(into runtime.Object) error { return s.decodeListItem(t.Context(), r, into) })
		require.NoError(t, err)
		require.False(t, shared, "an object over a sixteenth of the cache isn't kept")
		require.Equal(t, "red", color(obj))
	}
	require.Equal(t, "red", color(decodeWidget(t, s, r)))
	require.Empty(t, s.cache.c.entries)
}

// A store's objects leave the cache with the store.
func TestObjectCacheForgetsAGoneStore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := roomy()
		s, err := newStore(&Backend{cache: c}, widgetConfig("p"))
		require.NoError(t, err)
		other := widgetStore(t, "q", c)
		decodeWidget(t, s, widgetRow(t, s, newWidget("w", "red"), 5))
		decodeWidget(t, other, widgetRow(t, other, newWidget("w", "red"), 5))
		s.destroy()
		synctest.Wait()
		require.Len(t, c.entries, 1, "only the other store's object stays")
		for _, e := range c.entries {
			require.Equal(t, e.Value.(*cachedObject).size, c.bytes)
		}
		decodeWidget(t, s, widgetRow(t, s, newWidget("w", "red"), 6))
		require.Len(t, c.entries, 1, "a gone store keeps nothing")
	})
}

// A sweep drops any number of idle objects, a batch at a time.
func TestObjectCacheSweepsInBatches(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newObjectCache(ObjectCacheLimits{Size: 1 << 30, IdleTimeout: time.Minute})
		fill(c, "w", 2*removeBatch+10)
		time.Sleep(2 * time.Minute)
		require.True(t, c.sweepIdle(time.Now().Add(-time.Minute)), "a batch leaves more")
		require.Len(t, c.entries, removeBatch+10)
		c.sweep()
		require.Empty(t, c.entries)
		require.Zero(t, c.bytes)
		require.Zero(t, c.probBytes)
	})
}
