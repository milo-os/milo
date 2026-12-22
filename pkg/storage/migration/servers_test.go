package migration

import (
	"context"
	"errors"
	"maps"
	"net"
	"net/http"
	"os"
	"syscall"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// Only a server that is shutting down and refuses connections has stopped
// listening; any other answer could still be a server taking requests.
func TestStoppedListening(t *testing.T) {
	accepts := func(context.Context, string, string) (net.Conn, error) {
		client, server := net.Pipe()
		server.Close()
		return client, nil
	}
	fails := func(err error) Dialer {
		return func(context.Context, string, string) (net.Conn, error) {
			return nil, &net.OpError{Op: "dial", Net: "tcp", Err: err}
		}
	}
	refuses := fails(os.NewSyscallError("connect", syscall.ECONNREFUSED))
	pod := func(deleting bool, phase corev1.PodPhase) *corev1.Pod {
		p := &corev1.Pod{Status: corev1.PodStatus{Phase: phase, PodIP: "10.0.0.1"}}
		if deleting {
			p.DeletionTimestamp = &metav1.Time{}
		}
		return p
	}
	for name, c := range map[string]struct {
		pod     *corev1.Pod
		dial    Dialer
		stopped bool
		// drops is whether the port neither took nor refused the
		// connection.
		drops bool
	}{
		"shutting down and refusing":                          {pod(true, corev1.PodRunning), refuses, true, false},
		"shutting down and gone":                              {pod(true, corev1.PodSucceeded), accepts, true, false},
		"shutting down and listening":                         {pod(true, corev1.PodRunning), accepts, false, false},
		"shutting down and timing out":                        {pod(true, corev1.PodRunning), fails(os.ErrDeadlineExceeded), false, true},
		"shutting down and unreachable":                       {pod(true, corev1.PodRunning), fails(os.NewSyscallError("connect", syscall.EHOSTUNREACH)), false, true},
		"refusing but not shutting down, as while restarting": {pod(false, corev1.PodRunning), refuses, false, false},
		"evicted, which leaves no deletion timestamp":         {pod(false, corev1.PodFailed), accepts, true, false},
	} {
		t.Run(name, func(t *testing.T) {
			stopped, err := stoppedListening(t.Context(), c.dial, c.pod, 6443)
			require.Equal(t, c.stopped, stopped)
			require.Equal(t, c.drops, err != nil, "%v", err)
		})
	}
}

// A server's state comes from its storage metrics, and a server missing any
// runs a version that can't take part in a move.
func TestParseState(t *testing.T) {
	family := func(name string, value float64, labels ...*dto.LabelPair) *dto.MetricFamily {
		return &dto.MetricFamily{Name: &name, Metric: []*dto.Metric{{Gauge: &dto.Gauge{Value: &value}, Label: labels}}}
	}
	label := func(name, value string) *dto.LabelPair { return &dto.LabelPair{Name: &name, Value: &value} }
	families := map[string]*dto.MetricFamily{
		infoMetric: family(infoMetric, 1, label("version", "v1"), label("etcd_prefix", "/datum-core"), label("storage", "etcd"),
			label("migration", "milo/m"), label("shutdown_delay", "10s"), label("watch_termination_grace", "15s"),
			label("encryption_config", "sha256:aa")),
		identityMetric: family(identityMetric, 1, label("id", "etcd:00000000000000aa")),
	}
	for name, value := range map[string]float64{
		readOnlyMetric: 1, writesInFlightMetric: 2, writesStoppedMetric: 0,
		leasesReadOnlyMetric: 0, leaseWritesInFlightMetric: 1, leaseWritesStoppedMetric: 0,
		revisionFloorMetric: 0, modeChangeMetric: 3,
	} {
		families[name] = family(name, value)
	}

	state, err := parseState(families)
	require.NoError(t, err)
	require.Equal(t, ServerState{
		ReadOnly: true, WritesInFlight: 2, LeaseWrites: true, LeaseWritesInFlight: 1,
		Version: "v1", EtcdPrefix: "/datum-core", Storage: "etcd",
		Migration: "milo/m", ShutdownDelay: 10 * time.Second, WatchTerminationGrace: 15 * time.Second,
		EncryptionConfig: "sha256:aa", StorageID: "etcd:00000000000000aa", ModeChange: 3,
	}, state)

	for _, name := range []string{leaseWritesStoppedMetric, identityMetric, modeChangeMetric} {
		without := maps.Clone(families)
		delete(without, name)
		_, err = parseState(without)
		require.ErrorContains(t, err, name)
	}
}

func TestParseServing(t *testing.T) {
	family := func(name string, value float64, labels ...*dto.LabelPair) *dto.MetricFamily {
		return &dto.MetricFamily{Name: &name, Metric: []*dto.Metric{{Gauge: &dto.Gauge{Value: &value}, Label: labels}}}
	}
	label := func(name, value string) *dto.LabelPair { return &dto.LabelPair{Name: &name, Value: &value} }
	info := func(migration string) *dto.MetricFamily { return family(infoMetric, 1, label("migration", migration)) }
	for name, tc := range map[string]struct {
		families map[string]*dto.MetricFamily
		want     Serving
	}{
		"read-only, following a move": {families: map[string]*dto.MetricFamily{infoMetric: info("milo/m"), readOnlyMetric: family(readOnlyMetric, 1)},
			want: Serving{Name: "s", Migration: "milo/m"}},
		"read-write, following a move": {families: map[string]*dto.MetricFamily{infoMetric: info("milo/m"), readOnlyMetric: family(readOnlyMetric, 0)},
			want: Serving{Name: "s", Migration: "milo/m", Writes: true}},
		"following no move":         {families: map[string]*dto.MetricFamily{infoMetric: info("")}, want: Serving{Name: "s", Writes: true}},
		"from before storage moves": {families: map[string]*dto.MetricFamily{}, want: Serving{Name: "s", Writes: true}},
	} {
		t.Run(name, func(t *testing.T) { require.Equal(t, tc.want, parseServing("s", tc.families)) })
	}
}

// ReadyStates skips servers that aren't ready, whose metrics may not answer,
// and States still reads them.
func TestReadyStatesSkipsServersNotReady(t *testing.T) {
	labels := map[string]string{"app": "milo"}
	d := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: "milo", Name: "milo"},
		Spec:       appsv1.DeploymentSpec{Selector: &metav1.LabelSelector{MatchLabels: labels}},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "milo", Name: "milo-0", Labels: labels},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "192.0.2.1",
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}},
	}
	reader := fake.NewClientBuilder().WithObjects(d, pod).Build()
	unreachable := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("no route to host")
	})}
	servers := NewPodServers(reader, 6443, unreachable)
	key := types.NamespacedName{Namespace: "milo", Name: "milo"}

	_, err := servers.States(t.Context(), key)
	require.ErrorContains(t, err, "no route to host")
	ready, err := servers.ReadyStates(t.Context(), key)
	require.NoError(t, err)
	require.Empty(t, ready)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
