package migration

import (
	"net"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Only a server that is shutting down and refuses connections has stopped
// listening; any other answer could still be a server taking requests.
func TestStoppedListening(t *testing.T) {
	open, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { open.Close() })
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	closedPort := closed.Addr().(*net.TCPAddr).Port
	require.NoError(t, closed.Close())

	pod := func(deleting bool, phase corev1.PodPhase, ip string) *corev1.Pod {
		p := &corev1.Pod{Status: corev1.PodStatus{Phase: phase, PodIP: ip}}
		if deleting {
			p.DeletionTimestamp = &metav1.Time{}
		}
		return p
	}
	openPort := open.Addr().(*net.TCPAddr).Port
	for name, c := range map[string]struct {
		pod     *corev1.Pod
		port    int
		stopped bool
	}{
		"shutting down and refusing":                          {pod(true, corev1.PodRunning, "127.0.0.1"), closedPort, true},
		"shutting down and gone":                              {pod(true, corev1.PodSucceeded, ""), closedPort, true},
		"shutting down and listening":                         {pod(true, corev1.PodRunning, "127.0.0.1"), openPort, false},
		"refusing but not shutting down, as while restarting": {pod(false, corev1.PodRunning, "127.0.0.1"), closedPort, false},
		// TEST-NET-1 answers nothing: a timeout or an unreachable network
		// says nothing about the server.
		"shutting down and unreachable": {pod(true, corev1.PodRunning, "192.0.2.1"), closedPort, false},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, c.stopped, stoppedListening(t.Context(), c.pod, c.port))
		})
	}
}
