package migration

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"

	infrav1alpha1 "go.miloapis.com/milo/pkg/apis/infrastructure/v1alpha1"
)

// maxWatchTerminationGrace is the longest a source server may keep its
// watches open once it stops listening. Writes reopen on the destination
// then, and a client still watching the source sees none of them until its
// watch closes, which a leader election candidate waiting on a Lease can't
// afford for long.
const maxWatchTerminationGrace = 15 * time.Second

// checkShutdown fails unless each source server closes its watches within
// maxWatchTerminationGrace once it stops listening, and its pod gets long
// enough to stop that a kill doesn't drop every watch at once. It warns about
// a server that closes every watch at once anyway.
func checkShutdown(source *appsv1.Deployment, servers []ServerState) (warnings []string, err error) {
	grace := time.Duration(ptr.Deref(source.Spec.Template.Spec.TerminationGracePeriodSeconds, corev1.DefaultTerminationGracePeriodSeconds)) * time.Second
	for _, s := range servers {
		switch {
		case s.WatchTerminationGrace > maxWatchTerminationGrace:
			return nil, needsOperator("server %s keeps its watches open for %s once it stops listening, and a client on one sees no write on the destination until it closes; "+
				"set --shutdown-watch-termination-grace-period to at most %s", s.Name, s.WatchTerminationGrace, maxWatchTerminationGrace)
		case s.ShutdownDelay+s.WatchTerminationGrace >= grace:
			return nil, needsOperator("the source Deployment %s gives its pods %s to stop, no more than server %s's %s shutdown delay and %s watch grace, so a kill would drop every watch at once; "+
				"raise terminationGracePeriodSeconds", source.Name, grace, s.Name, s.ShutdownDelay, s.WatchTerminationGrace)
		case s.WatchTerminationGrace == 0:
			warnings = append(warnings, fmt.Sprintf("server %s closes every watch at once when it stops listening, so their clients reconnect together; "+
				"--shutdown-watch-termination-grace-period spreads them out", s.Name))
		}
	}
	return warnings, nil
}

// checkDestination fails unless the destination's pods pass the flags that
// make them follow this move and serve from the move's destination storage,
// which their servers otherwise show only once they start, with writes held.
// An argument that takes its value from the environment passes. It warns when
// the pods report ready late, which lengthens Start.
func checkDestination(m *infrav1alpha1.StorageMigration, destination *appsv1.Deployment) (warnings []string, err error) {
	migration := m.Namespace + "/" + m.Name
	engine := "etcd"
	if m.Spec.Destination.Type == infrav1alpha1.StorageTypeCockroachDB {
		engine = "cockroachdb"
	}
	for _, c := range destination.Spec.Template.Spec.Containers {
		args := append(slices.Clone(c.Command), c.Args...)
		follows, ok := flagValue(args, "--storage-migration")
		if !ok {
			continue
		}
		if !strings.Contains(follows, "$(") && follows != migration {
			return nil, needsOperator("the destination Deployment %s's servers follow storage migration %s, not %s", destination.Name, follows, migration)
		}
		if serves, _ := flagValue(args, "--storage-engine"); !strings.Contains(serves, "$(") && !strings.EqualFold(cmp.Or(serves, "etcd"), engine) {
			return nil, needsOperator("the destination Deployment %s's servers serve from %s, and this move's destination is %s", destination.Name, cmp.Or(serves, "etcd"), m.Spec.Destination.Type)
		}
		if p := c.ReadinessProbe; p != nil && (p.InitialDelaySeconds > 0 || cmp.Or(p.PeriodSeconds, 10) > 2) {
			warnings = append(warnings, fmt.Sprintf("the destination's servers report ready up to %ds after they are, which adds to Start; probe readiness every 2s from the start",
				p.InitialDelaySeconds+cmp.Or(p.PeriodSeconds, 10)))
		}
		return warnings, nil
	}
	return nil, needsOperator("the destination Deployment %s doesn't pass --storage-migration=%s, so its servers wouldn't follow the move", destination.Name, migration)
}

// flagValue returns the value of the last --name=value or --name value in
// args, and whether there is one.
func flagValue(args []string, name string) (string, bool) {
	value, ok := "", false
	for i, arg := range args {
		if v, found := strings.CutPrefix(arg, name+"="); found {
			value, ok = v, true
		} else if arg == name && i+1 < len(args) {
			value, ok = args[i+1], true
		}
	}
	return value, ok
}

// checkAccess fails unless the cutover may do everything the move needs of
// the cluster, other than suspending Flux, which would otherwise fail partway
// through, with writes held.
func (r *StorageMigrationReconciler) checkAccess(ctx context.Context, m *infrav1alpha1.StorageMigration) error {
	needs := []authorizationv1.ResourceAttributes{
		{Namespace: m.Namespace, Group: infrav1alpha1.GroupVersion.Group, Resource: "storagemigrations", Verb: "get"},
		{Namespace: m.Namespace, Group: infrav1alpha1.GroupVersion.Group, Resource: "storagemigrations", Subresource: "status", Verb: "update"},
		{Namespace: m.Namespace, Group: "apps", Resource: "deployments", Verb: "get"},
		{Namespace: m.Namespace, Group: "apps", Resource: "deployments", Verb: "patch"},
		{Namespace: m.Namespace, Resource: "services", Verb: "get"},
		{Namespace: m.Namespace, Resource: "services", Verb: "patch"},
		{Namespace: m.Namespace, Resource: "pods", Verb: "list"},
	}
	if b := m.Spec.EtcdBackup; b != nil {
		needs = append(needs, authorizationv1.ResourceAttributes{Namespace: b.Namespace, Group: "batch", Resource: "jobs", Verb: "list"})
	}
	return r.review(ctx, needs)
}

// review fails unless the cutover may do each of needs.
func (r *StorageMigrationReconciler) review(ctx context.Context, needs []authorizationv1.ResourceAttributes) error {
	var denied []string
	for _, attrs := range needs {
		review := &authorizationv1.SelfSubjectAccessReview{Spec: authorizationv1.SelfSubjectAccessReviewSpec{ResourceAttributes: &attrs}}
		if err := r.Client.Create(ctx, review); err != nil {
			return fmt.Errorf("review access to %s: %w", attrs.Resource, err)
		}
		if !review.Status.Allowed {
			denied = append(denied, accessName(attrs))
		}
	}
	if len(denied) > 0 {
		return needsOperator("the cutover may not %s", strings.Join(denied, ", "))
	}
	return nil
}

// accessName names attrs as "verb resource[/subresource] in namespace".
func accessName(attrs authorizationv1.ResourceAttributes) string {
	resource := attrs.Resource
	if attrs.Subresource != "" {
		resource += "/" + attrs.Subresource
	}
	return fmt.Sprintf("%s %s in %s", attrs.Verb, resource, attrs.Namespace)
}
