package migration

import (
	"context"
	"net"
	"os"
	"syscall"
	"testing"

	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
	}{
		"shutting down and refusing":                          {pod(true, corev1.PodRunning), refuses, true},
		"shutting down and gone":                              {pod(true, corev1.PodSucceeded), accepts, true},
		"shutting down and listening":                         {pod(true, corev1.PodRunning), accepts, false},
		"shutting down and timing out":                        {pod(true, corev1.PodRunning), fails(os.ErrDeadlineExceeded), false},
		"shutting down and unreachable":                       {pod(true, corev1.PodRunning), fails(os.NewSyscallError("connect", syscall.EHOSTUNREACH)), false},
		"refusing but not shutting down, as while restarting": {pod(false, corev1.PodRunning), refuses, false},
		"evicted, which leaves no deletion timestamp":         {pod(false, corev1.PodFailed), accepts, true},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, c.stopped, stoppedListening(t.Context(), c.dial, c.pod, 6443))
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
		infoMetric: family(infoMetric, 1, label("version", "v1"), label("etcd_prefix", "/datum-core"), label("storage", "etcd")),
	}
	for name, value := range map[string]float64{
		readOnlyMetric: 1, writesInFlightMetric: 2, writesStoppedMetric: 0,
		leasesReadOnlyMetric: 0, leaseWritesInFlightMetric: 1, leaseWritesStoppedMetric: 0,
	} {
		families[name] = family(name, value)
	}

	state, err := parseState(families)
	require.NoError(t, err)
	require.Equal(t, ServerState{
		ReadOnly: true, WritesInFlight: 2, LeaseWrites: true, LeaseWritesInFlight: 1,
		Version: "v1", EtcdPrefix: "/datum-core", Storage: "etcd",
	}, state)

	delete(families, leaseWritesStoppedMetric)
	_, err = parseState(families)
	require.ErrorContains(t, err, leaseWritesStoppedMetric)
}
