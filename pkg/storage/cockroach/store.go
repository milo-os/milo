package cockroach

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/storage"
	"k8s.io/apiserver/pkg/storage/etcd3"
	"k8s.io/apiserver/pkg/storage/value"
	"k8s.io/apiserver/pkg/storage/value/encrypt/identity"
)

// store is one resource's view of a project's objects.
type store struct {
	b              *Backend
	project        string
	lister         lister
	pathPrefix     string
	resourcePrefix string
	groupResource  schema.GroupResource
	codec          runtime.Codec
	versioner      storage.Versioner
	decoder        etcd3.Decoder
	newFunc        func() runtime.Object
	transformer    value.Transformer
	unsafeDeletion bool
	cache          *storeCache // nil without an object cache
	// alive ends when the store is destroyed. A store outlives the request
	// that built it, so it is not derived from one.
	alive   context.Context
	destroy context.CancelFunc
}

var _ storage.Interface = (*store)(nil)

// Config describes one resource's store.
type Config struct {
	// Project scopes every key and owns the resource-version counter. It is
	// empty for shared resources.
	Project string
	// PathPrefix is the etcd key prefix the resource would have used. It is the
	// transformer's authenticated data, so values stay compatible with etcd's.
	PathPrefix     string
	ResourcePrefix string
	GroupResource  schema.GroupResource
	Codec          runtime.Codec
	Transformer    value.Transformer
	NewFunc        func() runtime.Object
	// AllowUnsafeMalformedObjectDeletion reports corrupt objects as such and
	// lets the unsafe delete remove them, as the feature gate of that name
	// does for etcd3.
	AllowUnsafeMalformedObjectDeletion bool
	// MarkCorrupt treats every failure to transform or decode stored data as a
	// corrupt object, as etcd3's storage factory does with the gate on.
	MarkCorrupt bool
}

func newStore(b *Backend, c Config) (*store, error) {
	if b == nil || c.Codec == nil || c.NewFunc == nil {
		return nil, errors.New("cockroach storage: a backend, a codec and an object constructor are required")
	}
	if c.ResourcePrefix == "" {
		return nil, errors.New("cockroach storage: resource prefix is required")
	}
	pathPrefix := path.Join("/", c.PathPrefix)
	if !strings.HasSuffix(pathPrefix, "/") {
		pathPrefix += "/"
	}
	transformer := c.Transformer
	if transformer == nil {
		transformer = identity.NewEncryptCheckTransformer()
	}
	versioner := storage.APIObjectVersioner{}
	decoder := etcd3.NewDefaultDecoder(c.Codec, versioner)
	if c.MarkCorrupt {
		transformer = corruptMarkingTransformer{transformer}
		decoder = corruptMarkingDecoder{decoder}
	}
	s := &store{
		b:              b,
		project:        c.Project,
		pathPrefix:     pathPrefix,
		resourcePrefix: c.ResourcePrefix,
		groupResource:  c.GroupResource,
		codec:          c.Codec,
		versioner:      versioner,
		decoder:        decoder,
		newFunc:        c.NewFunc,
		transformer:    transformer,
		unsafeDeletion: c.AllowUnsafeMalformedObjectDeletion,
	}
	s.alive, s.destroy = context.WithCancel(context.Background())
	if b.cache != nil {
		s.cache = newStoreCache(b.cache, c.GroupResource)
		context.AfterFunc(s.alive, s.cache.drop)
	}
	s.lister = newLister(s.readList, b.hub, c.Project)
	return s, nil
}

func (s *store) corrupt(err error) bool { return s.unsafeDeletion && isCorrupt(err) }

// authData returns the etcd key of key, which is the transformer's
// authenticated data.
func (s *store) authData(key string) value.Context {
	return value.DefaultContext(s.pathPrefix + strings.TrimPrefix(key, "/"))
}

func (s *store) prepareKey(key string, recursive bool) (string, error) {
	return storage.PrepareKey(s.resourcePrefix, key, recursive)
}

func (s *store) Versioner() storage.Versioner { return s.versioner }

// readKey returns key's live row, or nil, and, with withRevision, the
// project's current revision.
func (s *store) readKey(ctx context.Context, key string, withRevision bool) (*row, int64, error) {
	start := time.Now()
	var current int64
	var live map[string]*row
	var rows pgx.Rows
	var err error
	if withRevision {
		rows, err = s.b.pool.Query(ctx, keysSQL, s.project, []string{"", key})
	} else {
		rows, err = s.b.pool.Query(ctx, keySQL, s.project, key)
	}
	if err == nil {
		current, live, err = s.b.collectKeys(rows)
	}
	observeOperation("get", start, err)
	return live[key], current, err
}

func (s *store) Get(ctx context.Context, key string, opts storage.GetOptions, out runtime.Object) error {
	preparedKey, err := s.prepareKey(key, false)
	if err != nil {
		return err
	}
	// A resource version of "" or "0" asks for no minimum.
	minimum := opts.ResourceVersion != "" && opts.ResourceVersion != "0"
	live, current, err := s.readKey(ctx, preparedKey, minimum)
	if err != nil {
		return err
	}
	if err := s.validateMinimumResourceVersion(opts.ResourceVersion, uint64(current)); err != nil {
		return err
	}
	if live == nil {
		if opts.IgnoreNotFound {
			return runtime.SetZeroValue(out)
		}
		return storage.NewKeyNotFoundError(preparedKey, 0)
	}
	err = s.decodeStored(ctx, preparedKey, live.rev, live.value, out)
	if c, ok := errors.AsType[*corruptObjectError](err); ok && s.unsafeDeletion {
		// The registry offers the unsafe delete for this error.
		return storage.NewCorruptObjError(preparedKey, c)
	}
	return err
}

func (s *store) GetCurrentResourceVersion(ctx context.Context) (uint64, error) {
	start := time.Now()
	rev, err := s.b.currentRevision(ctx, s.project)
	observeOperation("revision", start, err)
	return uint64(rev), err
}

func (s *store) Stats(ctx context.Context) (storage.Stats, error) {
	prefix, err := s.prepareKey(s.resourcePrefix, true)
	if err != nil {
		return storage.Stats{}, err
	}
	count, err := liveRows{q: s.b.pool, project: s.project, end: prefixEnd(prefix)}.count(ctx, prefix)
	return storage.Stats{ObjectCount: count}, err
}

// EnableResourceSizeEstimation does nothing, because Stats reports object
// counts only.
func (s *store) EnableResourceSizeEstimation(storage.KeysFunc) error { return nil }

func (s *store) ReadinessCheck() error { return nil }

// RequestWatchProgress does nothing. Only the watch cache asks for progress,
// and nothing caches these stores.
func (s *store) RequestWatchProgress(context.Context) error { return nil }

// CompactRevision returns the oldest revision the hub can replay for this
// project.
// Watches from before it get 410 Gone, as after an etcd compaction.
func (s *store) CompactRevision() int64 { return s.b.hub.compactRevision(s.project) }

func (s *store) validateMinimumResourceVersion(minimumResourceVersion string, actualRevision uint64) error {
	if minimumResourceVersion == "" {
		return nil
	}
	minimumRV, err := s.versioner.ParseResourceVersion(minimumResourceVersion)
	if err != nil {
		return apierrors.NewBadRequest(fmt.Sprintf("invalid resource version: %v", err))
	}
	if minimumRV > actualRevision {
		return storage.NewTooLargeResourceVersionError(minimumRV, actualRevision, 0)
	}
	return nil
}

// prefixEnd returns the first key after every key that starts with prefix.
func prefixEnd(prefix string) string {
	b := []byte(prefix)
	for i := len(b) - 1; i >= 0; i-- {
		if b[i] < 0xff {
			b[i]++
			return string(b[:i+1])
		}
	}
	return "\xff"
}
