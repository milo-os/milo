package migration

import (
	"cmp"
	"context"
	"fmt"
	"math"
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

// revisionBufferFactor is how many times as far as the source's revision can
// move during a move the revision buffer has to reach.
const revisionBufferFactor = 2

// checkRevisionBuffer measures how fast the source's revision moves, from
// every writer to the source, and fails unless the revision buffer covers
// revisionBufferFactor times as far as it can move before the move's last
// source server stops: the Copy and Start timeouts, the hold before Switch,
// the source pods' grace to stop, and a minute for the rest. Clients can
// learn revisions from the source until then, and Switch is the last point a
// move whose floor they reach can abort. Time at a gate isn't counted; a gate
// before Drain holds the source's servers up for as long as it stays. It says
// how fast the revision moves.
func (r *StorageMigrationReconciler) checkRevisionBuffer(ctx context.Context, m *infrav1alpha1.StorageMigration, source *appsv1.Deployment) (string, error) {
	if r.RevisionSample <= 0 {
		return "", needsOperator("the cutover's revision sample is %s, and has to be positive", r.RevisionSample)
	}
	copyTimeout, startTimeout := m.Spec.CopyTimeout.Duration, m.Spec.StartTimeout.Duration
	if copyTimeout <= 0 || startTimeout <= 0 {
		return "", needsOperator("Copy and Start need positive timeouts, since otherwise nothing bounds how far the source's revision moves before the move checks its floor")
	}
	first, err := r.Stores.SourceRevision(ctx)
	if err != nil {
		return "", err
	}
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-time.After(r.RevisionSample):
	}
	last, err := r.Stores.SourceRevision(ctx)
	if err != nil {
		return "", err
	}
	if last == first {
		return "", nil
	}
	grace := time.Duration(ptr.Deref(source.Spec.Template.Spec.TerminationGracePeriodSeconds, corev1.DefaultTerminationGracePeriodSeconds)) * time.Second
	longest := copyTimeout + startTimeout + r.SourceWatchHold + grace + time.Minute
	perSecond := float64(last-first) / r.RevisionSample.Seconds()
	moves := int64(math.Ceil(perSecond * longest.Seconds()))
	if m.Spec.RevisionBuffer < revisionBufferFactor*moves {
		return "", needsOperator("the source's revision moves %.1f a second, so up to %d in the %s a move can take before its last source server stops, and revisionBuffer is %d; "+
			"recreate the move with revisionBuffer at least %d, or shorter timeouts", perSecond, moves, longest, m.Spec.RevisionBuffer, revisionBufferFactor*moves)
	}
	return fmt.Sprintf("the source's revision moves %.1f a second, %d in the %s a move can take", perSecond, moves, longest), nil
}
