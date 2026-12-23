package app

import (
	"errors"
	"math"
	"runtime/debug"
	"slices"
	"testing"
	"time"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apiserver/pkg/server/options"
	"k8s.io/apiserver/pkg/storage/storagebackend"

	"go.miloapis.com/milo/pkg/storage/cockroach"
)

func TestStorageOptionsAreCommandLocal(t *testing.T) {
	first, second := newStorageOptions(), newStorageOptions()
	flags := pflag.NewFlagSet(t.Name(), pflag.ContinueOnError)
	first.addFlags(flags)
	require.NoError(t, flags.Parse([]string{
		"--storage-engine=cockroachdb",
		"--cockroachdb-dsn=postgresql://localhost/milo",
		"--cockroachdb-group-commit=false",
		"--cockroachdb-max-conns=8",
		"--cockroachdb-watch-replay-window=10m",
		"--cockroachdb-watch-lag-readiness=2m",
	}))
	require.NoError(t, first.validate())
	require.Equal(t, storageEngineCockroachDB, first.engine)
	require.False(t, first.groupCommit)
	require.Equal(t, int32(8), first.maxConns)
	require.Equal(t, 10*time.Minute, first.replayWindow)
	require.Equal(t, 2*time.Minute, first.lagReadiness)
	require.Equal(t, newStorageOptions(), second)
}

func TestStorageOptionsDSNFlagHidesPassword(t *testing.T) {
	const dsn = "postgresql://milo:secret@cockroachdb:26257/milo"
	o := newStorageOptions()
	flags := pflag.NewFlagSet(t.Name(), pflag.ContinueOnError)
	o.addFlags(flags)
	require.NoError(t, flags.Parse([]string{"--cockroachdb-dsn=" + dsn}))
	require.Equal(t, cockroach.DSN(dsn), o.dsn)
	require.Equal(t, "cockroachdb:26257/milo", flags.Lookup("cockroachdb-dsn").Value.String())
}

func TestStorageOptionsValidation(t *testing.T) {
	for name, change := range map[string]func(*storageOptions){
		"unknown engine":             func(o *storageOptions) { o.engine = "unknown" },
		"missing DSN":                func(o *storageOptions) { o.dsn = "" },
		"zero connections":           func(o *storageOptions) { o.maxConns = 0 },
		"negative project limit":     func(o *storageOptions) { o.projectWrites = -1 },
		"negative transaction limit": func(o *storageOptions) { o.transactions = -1 },
		"no admission wait":          func(o *storageOptions) { o.admissionWait = 0 },
		"no replay window":           func(o *storageOptions) { o.replayWindow = 0 },
		"no replay events":           func(o *storageOptions) { o.replayEvents = 0 },
		"negative lag readiness":     func(o *storageOptions) { o.lagReadiness = -time.Second },
	} {
		t.Run(name, func(t *testing.T) {
			o := newStorageOptions()
			o.engine, o.dsn = storageEngineCockroachDB, "postgresql://localhost/milo"
			change(&o)
			require.Error(t, o.validate())
		})
	}
	require.NoError(t, newStorageOptions().validate())
}

func TestStorageValidationPreservesUnrelatedErrors(t *testing.T) {
	missingEtcd := options.NewEtcdOptions(storagebackend.NewDefaultConfig("", nil)).Validate()
	require.NotEmpty(t, missingEtcd)
	other := errors.New("invalid serving configuration")
	for _, engine := range []string{storageEngineEtcd, storageEngineCockroachDB} {
		t.Run(engine, func(t *testing.T) {
			o := newStorageOptions()
			o.engine = engine
			got := o.withoutEtcdServersError(append(slices.Clone(missingEtcd), other))
			want := []error{other}
			if engine == storageEngineEtcd {
				want = append(slices.Clone(missingEtcd), other)
			}
			require.Equal(t, want, got)
		})
	}
}

// A size the operator gives is used as given, once it's a valid size.
func TestObjectCacheSizeFlag(t *testing.T) {
	parse := func(t *testing.T, args ...string) storageOptions {
		o := newStorageOptions()
		flags := pflag.NewFlagSet(t.Name(), pflag.ContinueOnError)
		o.addFlags(flags)
		require.NoError(t, flags.Parse(args))
		return o
	}
	for in, want := range map[string]int64{"512Mi": 512 << 20, "1.5Gi": 3 << 29, "2000000": 2000000, "0": 0, "1Gi": 1 << 30} {
		o := parse(t, "--cockroachdb-object-cache-size="+in)
		require.NoError(t, o.validateObjectCache(), in)
		require.Equal(t, want, o.objectCacheLimits().Size, in)
	}
	for _, in := range []string{"512m", "1.5", "-1Mi", "512Ki"} {
		o := parse(t, "--cockroachdb-object-cache-size="+in)
		require.ErrorContains(t, o.validateObjectCache(), "--cockroachdb-object-cache-size", in)
	}
	o := newStorageOptions()
	flags := pflag.NewFlagSet(t.Name(), pflag.ContinueOnError)
	o.addFlags(flags)
	require.Error(t, flags.Parse([]string{"--cockroachdb-object-cache-size=lots"}))

	// Without the flag, the default is capped by the memory limit.
	require.Equal(t, cappedObjectCacheSize(defaultObjectCacheSize, debug.SetMemoryLimit(-1)), parse(t).objectCacheLimits().Size)
}

func TestCappedObjectCacheSize(t *testing.T) {
	for name, tc := range map[string]struct{ size, limit, want int64 }{
		"no memory limit":      {size: defaultObjectCacheSize, limit: math.MaxInt64, want: defaultObjectCacheSize},
		"a large limit":        {size: defaultObjectCacheSize, limit: 8 << 30, want: defaultObjectCacheSize},
		"a 1Gi limit":          {size: defaultObjectCacheSize, limit: 1 << 30, want: (1 << 30) / 20},
		"a 512Mi limit":        {size: defaultObjectCacheSize, limit: 512 << 20, want: (512 << 20) / 20},
		"a tiny limit":         {size: defaultObjectCacheSize, limit: 16 << 20, want: 0},
		"the cache turned off": {size: 0, limit: 8 << 30, want: 0},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.want, cappedObjectCacheSize(tc.size, tc.limit))
		})
	}
}

func TestValidateObjectCache(t *testing.T) {
	for name, tc := range map[string]struct {
		set     func(*storageOptions)
		badFlag string // the flag the error names; empty when valid
	}{
		"defaults":          {set: func(*storageOptions) {}},
		"off":               {set: func(o *storageOptions) { o.objectCacheSize.Quantity = resource.MustParse("0") }},
		"a tiny size":       {set: func(o *storageOptions) { o.objectCacheSize.Quantity = resource.MustParse("512Ki") }, badFlag: "--cockroachdb-object-cache-size"},
		"no entries":        {set: func(o *storageOptions) { o.objectCache.Entries = 0 }, badFlag: "--cockroachdb-object-cache-entries"},
		"few entries":       {set: func(o *storageOptions) { o.objectCache.Entries = 50 }, badFlag: "--cockroachdb-object-cache-entries"},
		"no idle timeout":   {set: func(o *storageOptions) { o.objectCache.IdleTimeout = 0 }, badFlag: "--cockroachdb-object-cache-idle-timeout"},
		"tiny idle timeout": {set: func(o *storageOptions) { o.objectCache.IdleTimeout = time.Millisecond }, badFlag: "--cockroachdb-object-cache-idle-timeout"},
	} {
		t.Run(name, func(t *testing.T) {
			o := newStorageOptions()
			tc.set(&o)
			err := o.validateObjectCache()
			if tc.badFlag == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.badFlag)
			}
		})
	}
}
