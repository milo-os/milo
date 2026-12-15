package storagemode

import (
	"context"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	infrav1alpha1 "go.miloapis.com/milo/pkg/apis/infrastructure/v1alpha1"
)

// NewStorageMigrationListWatch lists and watches the StorageMigration
// namespace/name in the cluster config reaches.
func NewStorageMigrationListWatch(config *rest.Config, namespace, name string) (cache.ListerWatcher, error) {
	scheme := runtime.NewScheme()
	if err := infrav1alpha1.AddToScheme(scheme); err != nil {
		return nil, err
	}
	config = rest.CopyConfig(config)
	config.GroupVersion = &infrav1alpha1.GroupVersion
	config.APIPath = "/apis"
	config.NegotiatedSerializer = serializer.NewCodecFactory(scheme).WithoutConversion()
	client, err := rest.RESTClientFor(config)
	if err != nil {
		return nil, err
	}
	return cache.NewListWatchFromClient(client, "storagemigrations", namespace, fields.OneTermEqualSelector("metadata.name", name)), nil
}

// Follow makes the storage read-only, then keeps the guard in the mode the
// StorageMigration namespace/name, which lw lists and watches, gives servers
// on storage t, until ctx ends.
// It fails unless it reads a mode within timeout, so the server serves nothing
// before its mode is known. When the StorageMigration later gives no mode,
// goes away or can't be read, the guard keeps its mode, so a slow hosting
// cluster leaves reads up.
func Follow(ctx context.Context, lw cache.ListerWatcher, namespace, name string, t infrav1alpha1.StorageType, guard *Guard, timeout time.Duration) error {
	guard.SetReadOnly(true)
	informer := cache.NewTypedSharedIndexInformer[*infrav1alpha1.StorageMigration](
		cache.NewSharedIndexInformer(lw, &infrav1alpha1.StorageMigration{}, 0, cache.Indexers{}))
	registration, err := informer.AddTypedEventHandler(cache.TypedResourceEventHandlerFuncs[*infrav1alpha1.StorageMigration]{
		AddFunc:    func(m *infrav1alpha1.StorageMigration) { reconcile(guard, t, m) },
		UpdateFunc: func(_, m *infrav1alpha1.StorageMigration) { reconcile(guard, t, m) },
		DeleteFunc: func(cache.DeletedObject[*infrav1alpha1.StorageMigration]) {
			klog.InfoS("The StorageMigration was deleted; keeping the storage mode", "namespace", namespace, "name", name, "readOnly", guard.ReadOnly())
		},
	})
	if err != nil {
		return err
	}
	go informer.Run(ctx.Done())

	syncCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if !cache.WaitForCacheSync(syncCtx.Done(), registration.HasSynced) {
		return fmt.Errorf("cannot read StorageMigration %s/%s within %s", namespace, name, timeout)
	}
	obj, exists, err := informer.GetStore().GetByKey(namespace + "/" + name)
	switch {
	case err != nil:
		return err
	case !exists:
		return fmt.Errorf("StorageMigration %s/%s does not exist", namespace, name)
	case !obj.(*infrav1alpha1.StorageMigration).ModeFor(t).Valid():
		return fmt.Errorf("StorageMigration %s/%s gives no mode for %s storage", namespace, name, t)
	}
	return nil
}

// reconcile puts the guard in the mode m gives servers on storage t. It keeps
// the guard's mode when m gives none.
func reconcile(guard *Guard, t infrav1alpha1.StorageType, m *infrav1alpha1.StorageMigration) {
	mode := m.ModeFor(t)
	if !mode.Valid() {
		klog.InfoS("The StorageMigration gives no mode for this storage; keeping the storage mode",
			"storageMigration", klog.KObj(m), "storage", t, "readOnly", guard.ReadOnly())
		return
	}
	readOnly := mode == infrav1alpha1.StorageModeReadOnly
	if readOnly != guard.ReadOnly() {
		klog.InfoS("Changing the storage mode", "storageMigration", klog.KObj(m), "mode", mode)
	}
	guard.SetReadOnly(readOnly)
}
