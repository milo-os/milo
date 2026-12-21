package migration

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"sync"
	"syscall"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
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
	modeChangeMetric          = "milo_storage_mode_change"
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
	// dropping are the pods, by UID, already reported to drop connections
	// once they stopped listening.
	dropping *sync.Map
}

var _ Servers = PodServers{}

// NewPodServers returns PodServers that check whether a server listens by
// connecting to it, waiting a second at most.
func NewPodServers(reader client.Reader, port int, c *http.Client) PodServers {
	return PodServers{Reader: reader, Port: port, Client: c, Dial: (&net.Dialer{Timeout: time.Second}).DialContext, dropping: &sync.Map{}}
}

func (s PodServers) States(ctx context.Context, deployment types.NamespacedName) ([]ServerState, error) {
	return s.states(ctx, deployment, func(*corev1.Pod) bool { return true })
}

func (s PodServers) ReadyStates(ctx context.Context, deployment types.NamespacedName) ([]ServerState, error) {
	return s.states(ctx, deployment, podReady)
}

// states reads the state of the Deployment's running pods that include
// returns true for.
func (s PodServers) states(ctx context.Context, deployment types.NamespacedName, include func(*corev1.Pod) bool) ([]ServerState, error) {
	pods, err := s.pods(ctx, deployment)
	if err != nil {
		return nil, err
	}
	states := make([]ServerState, 0, len(pods))
	for _, pod := range pods {
		if pod.Status.Phase != corev1.PodRunning || pod.Status.PodIP == "" || !include(&pod) {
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
		stopped, err := stoppedListening(ctx, s.Dial, &pod, s.Port)
		if stopped {
			continue
		}
		listening = append(listening, pod.Name)
		if err == nil {
			continue
		}
		reported := false
		if s.dropping != nil {
			_, reported = s.dropping.LoadOrStore(pod.UID, true)
		}
		if !reported {
			klog.InfoS("A source server neither takes nor refuses connections while it shuts down, so Drain waits for its pod to exit",
				"pod", pod.Name, "err", err)
		}
	}
	return listening, nil
}

func (s PodServers) Serving(ctx context.Context, deployment types.NamespacedName) ([]Serving, error) {
	pods, err := s.pods(ctx, deployment)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var serving []Serving
	for _, pod := range pods {
		if pod.Status.Phase != corev1.PodRunning || pod.Status.PodIP == "" {
			continue
		}
		families, err := s.metrics(ctx, "https://"+net.JoinHostPort(pod.Status.PodIP, strconv.Itoa(s.Port))+"/metrics")
		if err != nil {
			serving = append(serving, Serving{Name: pod.Name, Ready: podReady(&pod), Err: err})
			continue
		}
		server := parseServing(pod.Name, families)
		server.Ready = podReady(&pod)
		serving = append(serving, server)
	}
	return serving, nil
}

// parseServing reads from a server's metrics whether it takes writes. A server
// that follows no StorageMigration, or doesn't say, takes them.
func parseServing(name string, families map[string]*dto.MetricFamily) Serving {
	serving := Serving{Name: name, Writes: true}
	if f := families[infoMetric]; f != nil && len(f.GetMetric()) == 1 {
		for _, l := range f.GetMetric()[0].GetLabel() {
			if l.GetName() == "migration" {
				serving.Migration = l.GetValue()
			}
		}
	}
	if f := families[readOnlyMetric]; serving.Migration != "" && f != nil && len(f.GetMetric()) == 1 {
		serving.Writes = f.GetMetric()[0].GetGauge().GetValue() == 0
	}
	return serving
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
// runs or its port refuses connections. A server closes its port for good
// once its shutdown delay ends. Any other answer leaves it listening, and a
// shutting-down server's port that neither takes nor refuses a connection,
// as when the network drops packets to closed ports, returns the dial's
// error.
func stoppedListening(ctx context.Context, dial Dialer, pod *corev1.Pod, port int) (bool, error) {
	switch {
	case terminated(pod):
		return true, nil
	case pod.DeletionTimestamp == nil:
		return false, nil
	case pod.Status.Phase != corev1.PodRunning || pod.Status.PodIP == "":
		return true, nil
	}
	conn, err := dial(ctx, "tcp", net.JoinHostPort(pod.Status.PodIP, strconv.Itoa(port)))
	switch {
	case err == nil:
		conn.Close()
		return false, nil
	case errors.Is(err, syscall.ECONNREFUSED):
		return true, nil
	}
	return false, err
}

func (s PodServers) state(ctx context.Context, url string) (ServerState, error) {
	families, err := s.metrics(ctx, url)
	if err != nil {
		return ServerState{}, err
	}
	return parseState(families)
}

// metrics reads and parses the metrics at url.
func (s PodServers) metrics(ctx context.Context, url string) (map[string]*dto.MetricFamily, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("read the metrics of %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("read the metrics of %s: %s", url, resp.Status)
	}
	parser := expfmt.NewTextParser(model.UTF8Validation)
	families, err := parser.TextToMetricFamilies(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("parse the metrics of %s: %w", url, err)
	}
	return families, nil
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
		ModeChange:          int64(gauge(modeChangeMetric)),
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
		case "encryption_config":
			state.EncryptionConfig = v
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

func podReady(pod *corev1.Pod) bool {
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// terminated reports whether pod's containers all stopped for good.
func terminated(pod *corev1.Pod) bool {
	return pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed
}
