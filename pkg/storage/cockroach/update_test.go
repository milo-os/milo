package cockroach

import (
	"context"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/apiserver/pkg/apis/example"
	"k8s.io/apiserver/pkg/storage"
	"k8s.io/component-base/metrics/testutil"
)

const hubTestKey = "/pods/test-ns/a"

// hubFixture is a pod written through s, and a store on the same database
// whose hub holds only what the test puts in it.
type hubFixture struct {
	t      *testing.T
	ctx    context.Context
	s      testStore
	cached testStore
	hub    *hub
	key    string
	pre    *storage.Preconditions
}

func newHubFixture(t *testing.T) *hubFixture {
	ctx, s := testSetup(t)
	key, err := s.prepareKey(hubTestKey, false)
	require.NoError(t, err)
	h := memoryHub()
	f := &hubFixture{
		t: t, ctx: ctx, s: s, hub: h, key: key,
		cached: newTestStore(t, &Backend{pool: s.b.pool, committer: s.b.committer, revTS: s.b.revTS, hub: h}, testConfig(s.project)),
	}
	f.create("first")
	return f
}

func (f *hubFixture) create(uid types.UID) {
	pod := &example.Pod{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "test-ns", UID: uid}}
	require.NoError(f.t, f.s.Create(f.ctx, hubTestKey, pod, &example.Pod{}, 0))
}

// recreate deletes the pod and creates it again with a new UID, which the
// following operation requires.
func (f *hubFixture) recreate() {
	require.NoError(f.t, f.s.Delete(f.ctx, hubTestKey, &example.Pod{}, nil, storage.ValidateAllObjectFunc, nil, storage.DeleteOptions{}))
	f.create("second")
	uid := types.UID("second")
	f.pre = &storage.Preconditions{UID: &uid}
}

// write sets the pod's label n through s, so a version in f's hub is stale.
func (f *hubFixture) write(n string) {
	require.NoError(f.t, f.s.GuaranteedUpdate(f.ctx, hubTestKey, &example.Pod{}, false, nil,
		func(obj runtime.Object, _ storage.ResponseMeta) (runtime.Object, *uint64, error) {
			pod := obj.(*example.Pod)
			pod.Labels = map[string]string{"n": n}
			return pod, nil, nil
		}, nil))
}

func (f *hubFixture) stored() *row {
	r, _, err := f.s.readKey(f.ctx, f.key, false)
	require.NoError(f.t, err)
	return r
}

// remember makes e the only event f's hub holds for the project.
func (f *hubFixture) remember(e *feedEvent) {
	f.hub.mu.Lock()
	defer f.hub.mu.Unlock()
	p := f.hub.newProjectStream(e.rev - 1)
	p.seq.log.push(e)
	f.hub.projects[f.s.project] = p
}

func (f *hubFixture) rememberStored() {
	r := f.stored()
	f.remember(&feedEvent{op: watch.Modified, key: r.key, rev: r.rev, value: r.value})
}

// An update or delete starts from the hub's newest version of its key, and
// reads the key only when the hub can't give it one. A version that a later
// write replaced still ends at the current row.
func TestUpdateStartsFromTheHubsRecentWrite(t *testing.T) {
	increment := func(obj runtime.Object, _ storage.ResponseMeta) (runtime.Object, *uint64, error) {
		pod := obj.(*example.Pod)
		n, _ := strconv.Atoi(pod.Labels["n"])
		pod.Labels = map[string]string{"n": strconv.Itoa(n + 1)}
		return pod, nil, nil
	}
	unchanged := func(obj runtime.Object, _ storage.ResponseMeta) (runtime.Object, *uint64, error) {
		return obj, nil, nil
	}

	cases := []struct {
		name  string
		setup func(*hubFixture)
		// update is the update to run, or nil to delete the pod.
		update storage.UpdateFunc
		reads  uint64
		// want is the pod's label n afterwards, or "" when it's gone.
		want    string
		noWrite bool
	}{{
		name:   "current version",
		setup:  (*hubFixture).rememberStored,
		update: increment,
		want:   "1",
	}, {
		name: "stale version",
		setup: func(f *hubFixture) {
			f.rememberStored()
			f.write("5")
		},
		update: increment,
		want:   "6",
	}, {
		name:   "project unknown to the hub",
		setup:  func(*hubFixture) {},
		update: increment,
		reads:  1,
		want:   "1",
	}, {
		name: "newest event is a delete",
		setup: func(f *hubFixture) {
			r := f.stored()
			f.remember(&feedEvent{op: watch.Deleted, key: r.key, rev: r.rev, value: r.value})
		},
		update: increment,
		reads:  1,
		want:   "1",
	}, {
		name: "version that doesn't decode",
		setup: func(f *hubFixture) {
			r := f.stored()
			f.remember(&feedEvent{op: watch.Modified, key: r.key, rev: r.rev, value: []byte("not a pod")})
		},
		update: increment,
		reads:  1,
		want:   "1",
	}, {
		name: "no-op update from a stale version",
		setup: func(f *hubFixture) {
			f.rememberStored()
			f.write("5")
		},
		update:  unchanged,
		reads:   1,
		want:    "5",
		noWrite: true,
	}, {
		name: "update whose precondition fails on a stale version",
		setup: func(f *hubFixture) {
			f.rememberStored()
			f.recreate()
		},
		update: increment,
		reads:  1,
		want:   "1",
	}, {
		name:  "delete from the current version",
		setup: (*hubFixture).rememberStored,
	}, {
		name: "delete from a stale version",
		setup: func(f *hubFixture) {
			f.rememberStored()
			f.write("5")
		},
	}, {
		name: "delete whose precondition fails on a stale version",
		setup: func(f *hubFixture) {
			f.rememberStored()
			f.recreate()
		},
		reads: 1,
	}}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newHubFixture(t)
			c.setup(f)
			before := f.stored()

			reads, err := testutil.GetHistogramMetricCount(dbOperations.WithLabelValues("get"))
			require.NoError(t, err)
			out := &example.Pod{}
			if c.update != nil {
				require.NoError(t, f.cached.GuaranteedUpdate(f.ctx, hubTestKey, out, false, f.pre, c.update, nil))
			} else {
				require.NoError(t, f.cached.Delete(f.ctx, hubTestKey, out, f.pre, storage.ValidateAllObjectFunc, nil, storage.DeleteOptions{}))
			}
			after, err := testutil.GetHistogramMetricCount(dbOperations.WithLabelValues("get"))
			require.NoError(t, err)
			require.Equal(t, c.reads, after-reads, "reads")

			stored := f.stored()
			if c.want == "" {
				require.Nil(t, stored)
				return
			}
			require.NotNil(t, stored)
			require.Equal(t, c.want, out.Labels["n"], "returned object")
			got := &example.Pod{}
			require.NoError(t, f.s.Get(f.ctx, hubTestKey, storage.GetOptions{}, got))
			require.Equal(t, c.want, got.Labels["n"], "stored object")
			if c.noWrite {
				require.Equal(t, before.rev, stored.rev, "a no-op update writes nothing")
			}
		})
	}
}
