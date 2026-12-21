package migration

import (
	"context"
	"fmt"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	infrav1alpha1 "go.miloapis.com/milo/pkg/apis/infrastructure/v1alpha1"
)

// Retire deletes the StorageMigration key once no server of its source or
// destination Deployment follows it, since those can't start without it. A
// server whose metrics don't answer, ready or not, counts as following it. Servers of other
// Deployments aren't checked.
func Retire(ctx context.Context, c client.Client, servers Servers, key types.NamespacedName) (string, error) {
	m := &infrav1alpha1.StorageMigration{}
	if err := c.Get(ctx, key, m); apierrors.IsNotFound(err) {
		return fmt.Sprintf("StorageMigration %s is already gone", key), nil
	} else if err != nil {
		return "", err
	}
	var following []string
	for _, side := range []infrav1alpha1.StorageMigrationEndpoint{m.Spec.Source, m.Spec.Destination} {
		serving, err := servers.Serving(ctx, deploymentKey(m, side))
		if err != nil {
			return "", fmt.Errorf("couldn't read the servers of Deployment %s, so StorageMigration %s stays: %w", side.DeploymentRef.Name, key, err)
		}
		for _, s := range serving {
			if s.Err != nil {
				return "", fmt.Errorf("couldn't read server %s of Deployment %s, so StorageMigration %s stays: %w", s.Name, side.DeploymentRef.Name, key, s.Err)
			}
			if s.Migration == key.String() {
				following = append(following, s.Name)
			}
		}
	}
	if len(following) > 0 {
		return "", fmt.Errorf("StorageMigration %s stays, since servers %s still follow it and couldn't restart without it. Roll them out without --storage-migration first",
			key, strings.Join(following, ", "))
	}
	if controllerutil.ContainsFinalizer(m, infrav1alpha1.FollowedByServersFinalizer) {
		patch := client.MergeFromWithOptions(m.DeepCopy(), client.MergeFromWithOptimisticLock{})
		controllerutil.RemoveFinalizer(m, infrav1alpha1.FollowedByServersFinalizer)
		if err := c.Patch(ctx, m, patch); err != nil {
			return "", err
		}
	}
	if err := c.Delete(ctx, m, client.Preconditions{UID: &m.UID}); client.IgnoreNotFound(err) != nil {
		return "", err
	}
	return fmt.Sprintf("Deleted StorageMigration %s, which no server follows", key), nil
}
