package app

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"go.miloapis.com/milo/internal/apiserver/storage/storagemode"
	infrav1alpha1 "go.miloapis.com/milo/pkg/apis/infrastructure/v1alpha1"
)

// A server asks for progress a few rounds each time it turns read-only, and
// never while it takes writes.
func TestRequestProgressWhileReadOnly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var guard storagemode.Guard
		var calls atomic.Int32
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go requestProgressWhileReadOnly(ctx, &guard, time.Second, 3, func(context.Context) error {
			calls.Add(1)
			return nil
		})
		wait := func(d time.Duration) {
			time.Sleep(d)
			synctest.Wait()
		}

		wait(10 * time.Second)
		require.Zero(t, calls.Load(), "no request while the server takes writes")

		guard.SetMode(infrav1alpha1.StorageModeReadOnlyExceptLeases)
		wait(10 * time.Second)
		require.EqualValues(t, 3, calls.Load())

		guard.SetMode(infrav1alpha1.StorageModeReadOnly)
		wait(10 * time.Second)
		require.EqualValues(t, 3, calls.Load(), "a stricter read-only mode starts no new rounds")

		guard.SetMode(infrav1alpha1.StorageModeReadWrite)
		wait(2 * time.Second)
		guard.SetMode(infrav1alpha1.StorageModeReadOnlyExceptLeases)
		wait(10 * time.Second)
		require.EqualValues(t, 6, calls.Load(), "the next freeze gets its own rounds")
	})
}
