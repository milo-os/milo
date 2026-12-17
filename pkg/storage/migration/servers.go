package migration

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"syscall"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Metric names the API servers export about their storage.
const (
	readOnlyMetric            = "milo_storage_read_only"
	writesInFlightMetric      = "milo_storage_writes_in_flight"
	writesStoppedMetric       = "milo_storage_writes_stopped"
	leasesReadOnlyMetric      = "milo_storage_leases_read_only"
	leaseWritesInFlightMetric = "milo_storage_lease_writes_in_flight"
	leaseWritesStoppedMetric  = "milo_storage_lease_writes_stopped"
	infoMetric                = "milo_storage_info"
	identityMetric            = "milo_storage_identity"
	revisionFloorMetric       = "milo_storage_revision_floor"
)

// Dialer opens a connection, as net.Dialer.DialContext does.
type Dialer func(ctx context.Context, network, address string) (net.Conn, error)

// PodServers reads the storage state of a Deployment's API servers from
// each pod's metrics.
type PodServers struct {
	Reader client.Reader
	// Port is the servers' secure port, where they serve /metrics.
	Port int
	// Client verifies the servers' certificate, which names them by Service
	// rather than pod IP, and authenticates to the metrics endpoints.
	Client *http.Client
	// Dial checks whether a server still listens.
	Dial Dialer
}

var _ Servers = PodServers{}

// NewPodServers returns PodServers that check whether a server listens by
// connecting to it, waiting a second at most.
func NewPodServers(reader client.Reader, port int, c *http.Client) PodServers {
	return PodServers{Reader: reader, Port: port, Client: c, Dial: (&net.Dialer{Timeout: time.Second}).DialContext}
}

func (s PodServers) States(ctx context.Context, deployment types.NamespacedName) ([]ServerState, error) {
	pods, err := s.pods(ctx, deployment)
	if err != nil {
		return nil, err
	}
	states := make([]ServerState, 0, len(pods))
	for _, pod := range pods {
		if pod.Status.Phase != corev1.PodRunning || pod.Status.PodIP == "" {
			continue
		}
		state, err := s.state(ctx, "https://"+net.JoinHostPort(pod.Status.PodIP, strconv.Itoa(s.Port))+"/metrics")
		if err != nil {
			return nil, fmt.Errorf("pod %s: %w", pod.Name, err)
		}
		state.Name = pod.Name
		states = append(states, state)
	}
	return states, nil
}

func (s PodServers) Listening(ctx context.Context, deployment types.NamespacedName) ([]string, error) {
	pods, err := s.pods(ctx, deployment)
	if err != nil {
		return nil, err
	}
	var listening []string
	for _, pod := range pods {
		if !stoppedListening(ctx, s.Dial, &pod, s.Port) {
			listening = append(listening, pod.Name)
		}
	}
	return listening, nil
}

// pods returns the pods deployment selects.
func (s PodServers) pods(ctx context.Context, deployment types.NamespacedName) ([]corev1.Pod, error) {
	d := &appsv1.Deployment{}
	if err := s.Reader.Get(ctx, deployment, d); err != nil {
		return nil, err
	}
	pods := &corev1.PodList{}
	if err := s.Reader.List(ctx, pods, client.InNamespace(d.Namespace), client.MatchingLabels(d.Spec.Selector.MatchLabels)); err != nil {
		return nil, err
	}
	return pods.Items, nil
}

// stoppedListening reports whether pod takes no new request: it has
// terminated, such as when evicted, or it is shutting down and no longer
// runs or its port refuses connections. A server
// closes its port for good once its shutdown delay ends. Any other answer,
// a timeout included, leaves it listening.
func stoppedListening(ctx context.Context, dial Dialer, pod *corev1.Pod, port int) bool {
	switch {
	case terminated(pod):
		return true
	case pod.DeletionTimestamp == nil:
		return false
	case pod.Status.Phase != corev1.PodRunning || pod.Status.PodIP == "":
		return true
	}
	conn, err := dial(ctx, "tcp", net.JoinHostPort(pod.Status.PodIP, strconv.Itoa(port)))
	if err == nil {
		conn.Close()
		return false
	}
	return errors.Is(err, syscall.ECONNREFUSED)
}

func (s PodServers) state(ctx context.Context, url string) (ServerState, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return ServerState{}, err
	}
	resp, err := s.Client.Do(req)
	if err != nil {
		return ServerState{}, fmt.Errorf("read the metrics of %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ServerState{}, fmt.Errorf("read the metrics of %s: %s", url, resp.Status)
	}
	parser := expfmt.NewTextParser(model.UTF8Validation)
	families, err := parser.TextToMetricFamilies(resp.Body)
	if err != nil {
		return ServerState{}, fmt.Errorf("parse the metrics of %s: %w", url, err)
	}
	return parseState(families)
}

// parseState reads a server's state from its metrics.
func parseState(families map[string]*dto.MetricFamily) (ServerState, error) {
	var missing []string
	metric := func(name string) *dto.Metric {
		f := families[name]
		if f == nil || len(f.GetMetric()) != 1 {
			missing = append(missing, name)
			return &dto.Metric{}
		}
		return f.GetMetric()[0]
	}
	gauge := func(name string) float64 { return metric(name).GetGauge().GetValue() }
	state := ServerState{
		ReadOnly:            gauge(readOnlyMetric) == 1,
		WritesInFlight:      int64(gauge(writesInFlightMetric)),
		WritesStopped:       gauge(writesStoppedMetric) == 1,
		LeaseWrites:         gauge(leasesReadOnlyMetric) == 0,
		LeaseWritesInFlight: int64(gauge(leaseWritesInFlightMetric)),
		LeaseWritesStopped:  gauge(leaseWritesStoppedMetric) == 1,
		RevisionFloor:       int64(gauge(revisionFloorMetric)),
	}
	var errs []error
	duration := func(label string, v string) time.Duration {
		d, err := time.ParseDuration(v)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s %s label: %w", infoMetric, label, err))
		}
		return d
	}
	for _, l := range metric(infoMetric).GetLabel() {
		switch v := l.GetValue(); l.GetName() {
		case "version":
			state.Version = v
		case "etcd_prefix":
			state.EtcdPrefix = v
		case "storage":
			state.Storage = v
		case "migration":
			state.Migration = v
		case "shutdown_delay":
			state.ShutdownDelay = duration(l.GetName(), v)
		case "watch_termination_grace":
			state.WatchTerminationGrace = duration(l.GetName(), v)
		}
	}
	for _, l := range metric(identityMetric).GetLabel() {
		if l.GetName() == "id" {
			state.StorageID = l.GetValue()
		}
	}
	if len(missing) > 0 {
		return ServerState{}, fmt.Errorf("the server doesn't report %v; it runs a version without storage moves, or follows none", missing)
	}
	return state, errors.Join(errs...)
}

// terminated reports whether pod's containers all stopped for good.
func terminated(pod *corev1.Pod) bool {
	return pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed
}
