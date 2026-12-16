package migration

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"net"
	"net/http"
	"strconv"
	"syscall"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	clientv3 "go.etcd.io/etcd/client/v3"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"go.miloapis.com/milo/pkg/storage/cockroach"
)

// EtcdToCockroachDB are the stores of a move from etcd to CockroachDB.
type EtcdToCockroachDB struct {
	Etcd   clientv3.KV
	Layout EtcdLayout
	// DSN is the CockroachDB database's connection string.
	DSN string
}

var _ Stores = EtcdToCockroachDB{}

func (s EtcdToCockroachDB) SourceRevision(ctx context.Context) (int64, error) {
	return EtcdRevision(ctx, s.Etcd)
}

func (s EtcdToCockroachDB) ImportedFloor(ctx context.Context) (int64, bool, error) {
	return cockroach.ImportedRevisionFloor(ctx, s.DSN)
}

func (s EtcdToCockroachDB) Import(ctx context.Context, rev, floor int64) error {
	return compacted(rev, cockroach.ImportFromEtcd(ctx, s.DSN, rev, floor, true, ReadEtcd(ctx, s.Etcd, s.Layout, rev)))
}

func (s EtcdToCockroachDB) Compare(ctx context.Context, rev int64) (int, []Difference, error) {
	n, diffs, err := Compare(ReadEtcd(ctx, s.Etcd, s.Layout, rev), cockroach.ReadObjects(ctx, s.DSN))
	return n, diffs, compacted(rev, err)
}

// Preflight checks CockroachDB can take an import, and reads every object
// under the layout from etcd, which fails on a key attached to a lease and
// shows how long the copy will read for.
func (s EtcdToCockroachDB) Preflight(ctx context.Context) (string, error) {
	if err := cockroach.CheckImportTarget(ctx, s.DSN); err != nil {
		return "", needsOperator("CockroachDB can't take the import: %v", err)
	}
	rev, err := EtcdRevision(ctx, s.Etcd)
	if err != nil {
		return "", err
	}
	n, took, err := timedCount(ReadEtcd(ctx, s.Etcd, s.Layout, rev))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("etcd holds %d objects, read in %s; CockroachDB is empty", n, took), nil
}

func (s EtcdToCockroachDB) SyncLeasesToDestination(ctx context.Context) error {
	leases, err := readEtcdLeases(ctx, s.Etcd, s.Layout)
	if err != nil {
		return err
	}
	return syncLeasesToCockroach(ctx, s.DSN, leases)
}

func (s EtcdToCockroachDB) SyncLeasesToSource(ctx context.Context) error {
	leases, err := readCockroachLeases(ctx, s.DSN)
	if err != nil {
		return err
	}
	return syncLeasesToEtcd(ctx, s.Etcd, s.Layout, leases)
}

func (s EtcdToCockroachDB) Reset(ctx context.Context) error {
	if err := cockroach.ResetImport(ctx, s.DSN); err != nil {
		return needsOperator("remove the import from CockroachDB: %v", err)
	}
	return nil
}

// Finish removes the marker a finished move back left in etcd, which would
// stop the next move back. The rest of etcd stays, as it was at the copy.
func (s EtcdToCockroachDB) Finish(ctx context.Context) (string, error) {
	removed, err := removeMarker(ctx, s.Etcd)
	if err != nil || !removed {
		return "", err
	}
	return "removed the marker of an earlier move back from etcd", nil
}

// timedCount returns how many objects objects yields, and how long reading
// them took, to the millisecond.
func timedCount(objects iter.Seq2[cockroach.Object, error]) (int, time.Duration, error) {
	start := time.Now()
	n := 0
	for _, err := range objects {
		if err != nil {
			return n, 0, err
		}
		n++
	}
	return n, time.Since(start).Round(time.Millisecond), nil
}

// CockroachDBToEtcd are the stores of a move back from CockroachDB to etcd.
type CockroachDBToEtcd struct {
	// DSN is the CockroachDB database's connection string.
	DSN    string
	Etcd   *clientv3.Client
	Layout EtcdLayout
	Raise  RaiseOptions
}

var _ Stores = CockroachDBToEtcd{}

func (s CockroachDBToEtcd) SourceRevision(ctx context.Context) (int64, error) {
	return cockroach.HighestRevision(ctx, s.DSN)
}

func (s CockroachDBToEtcd) ImportedFloor(ctx context.Context) (int64, bool, error) {
	m, ok, err := readMarker(ctx, s.Etcd)
	return m.Floor, ok, err
}

// Import raises etcd's revision to floor, so every object it writes gets a
// revision above any CockroachDB issued, mirrors CockroachDB's objects into
// etcd, records that, then compacts etcd, so a watch or read from before
// gets 410 Gone.
func (s CockroachDBToEtcd) Import(ctx context.Context, _, floor int64) error {
	if err := RaiseEtcdRevision(ctx, s.Etcd, floor, s.Raise); err != nil {
		return err
	}
	if _, err := MirrorToEtcd(ctx, s.Etcd, s.Layout, cockroach.ReadObjects(ctx, s.DSN)); err != nil {
		return err
	}
	rev, err := EtcdRevision(ctx, s.Etcd)
	if err != nil {
		return err
	}
	if err := writeMarker(ctx, s.Etcd, etcdMarker{Floor: floor, MirrorRevision: rev}); err != nil {
		return err
	}
	return compact(ctx, s.Etcd, rev)
}

// Compare compares CockroachDB's objects with etcd's by value, since the copy
// gave each a new revision, and fails when a key under the layout other than
// a Lease changed after the copy.
func (s CockroachDBToEtcd) Compare(ctx context.Context, _ int64) (int, []Difference, error) {
	m, ok, err := readMarker(ctx, s.Etcd)
	if err != nil {
		return 0, nil, err
	}
	if !ok {
		return 0, nil, needsOperator("etcd holds no finished copy to compare")
	}
	var changed []string
	etcd := func(yield func(cockroach.Object, error) bool) {
		for o, err := range ReadEtcd(ctx, s.Etcd, s.Layout, 0) {
			if err == nil && o.Revision > m.MirrorRevision && !isLease(o.Key) {
				changed = append(changed, s.Layout.etcdKey(o))
			}
			if !yield(o, err) {
				return
			}
		}
	}
	n, diffs, err := CompareValues(cockroach.ReadObjects(ctx, s.DSN), etcd)
	if err == nil && len(changed) > 0 {
		err = needsOperator("%d keys in etcd changed after the copy at revision %d, such as %s", len(changed), m.MirrorRevision, changed[0])
	}
	return n, diffs, err
}

// Preflight checks no CockroachDB object expires, since etcd would need a
// lease for it, that every object fits in one etcd request, that etcd holds
// no earlier copy, and that etcd's databases have room for the raise. It says
// how far etcd's revision has to rise.
func (s CockroachDBToEtcd) Preflight(ctx context.Context) (string, error) {
	expiring, err := cockroach.ExpiringObjects(ctx, s.DSN)
	if err != nil {
		return "", err
	}
	if expiring > 0 {
		return "", needsOperator("%d CockroachDB objects expire, which a copy into etcd would keep forever", expiring)
	}
	if _, ok, err := readMarker(ctx, s.Etcd); err != nil {
		return "", err
	} else if ok {
		return "", needsOperator("etcd holds an earlier copy; abort that move first")
	}
	if err := checkDBSize(ctx, s.Etcd, s.Raise.MaxDBSizeInUse); err != nil {
		return "", err
	}
	highest, err := cockroach.HighestRevision(ctx, s.DSN)
	if err != nil {
		return "", err
	}
	rev, err := EtcdRevision(ctx, s.Etcd)
	if err != nil {
		return "", err
	}
	var largest largestObject
	n, took, err := timedCount(largest.track(s.Layout, cockroach.ReadObjects(ctx, s.DSN)))
	if err != nil {
		return "", err
	}
	if err := largest.check(); err != nil {
		return "", err
	}
	return fmt.Sprintf("CockroachDB holds %d objects, read in %s, the largest %d bytes; etcd's revision has to rise by %d", n, took, largest.bytes, max(0, highest-rev)), nil
}

// largestObject is the object with the largest etcd key and value it has
// seen.
type largestObject struct {
	key   string
	bytes int
}

// track yields objects, and records the largest.
func (l *largestObject) track(layout EtcdLayout, objects iter.Seq2[cockroach.Object, error]) iter.Seq2[cockroach.Object, error] {
	return func(yield func(cockroach.Object, error) bool) {
		for o, err := range objects {
			if err == nil {
				if key := layout.etcdKey(o); len(key)+len(o.Value) > l.bytes {
					l.key, l.bytes = key, len(key)+len(o.Value)
				}
			}
			if !yield(o, err) {
				return
			}
		}
	}
}

// check fails when the largest object doesn't fit in one etcd request.
func (l largestObject) check() error {
	if l.bytes > maxObjectBytes {
		return needsOperator("%s takes %d bytes, more than the %d etcd takes in one request; shrink or delete it before moving back", l.key, l.bytes, maxObjectBytes)
	}
	return nil
}

func (s CockroachDBToEtcd) SyncLeasesToDestination(ctx context.Context) error {
	return EtcdToCockroachDB{Etcd: s.Etcd, Layout: s.Layout, DSN: s.DSN}.SyncLeasesToSource(ctx)
}

func (s CockroachDBToEtcd) SyncLeasesToSource(ctx context.Context) error {
	return EtcdToCockroachDB{Etcd: s.Etcd, Layout: s.Layout, DSN: s.DSN}.SyncLeasesToDestination(ctx)
}

// Reset removes the marker of a copy into etcd. The copied objects stay, and a
// later copy writes over them.
func (s CockroachDBToEtcd) Reset(ctx context.Context) error {
	_, err := removeMarker(ctx, s.Etcd)
	return err
}

// Finish empties CockroachDB, whose objects etcd now holds, so the next move
// from etcd can import into it, and removes the copy's marker from etcd,
// which would stop the next move back.
func (s CockroachDBToEtcd) Finish(ctx context.Context) (string, error) {
	removed, err := cockroach.EmptyDatabase(ctx, s.DSN)
	if err != nil {
		return "", fmt.Errorf("empty CockroachDB: %w", err)
	}
	if _, err := removeMarker(ctx, s.Etcd); err != nil {
		return "", err
	}
	return fmt.Sprintf("removed %d objects and the revision floor from CockroachDB, and the copy's marker from etcd", removed), nil
}

// compacted tells an operator when etcd no longer holds revision rev, which a
// retry can't change.
func compacted(rev int64, err error) error {
	if errors.Is(err, rpctypes.ErrCompacted) {
		return needsOperator("etcd compacted past revision %d, so the copy can't read it; start the move over", rev)
	}
	return err
}

// Metric names the API servers export about their storage.
const (
	readOnlyMetric            = "milo_storage_read_only"
	writesInFlightMetric      = "milo_storage_writes_in_flight"
	leaseWritesMetric         = "milo_storage_lease_writes"
	leaseWritesInFlightMetric = "milo_storage_lease_writes_in_flight"
	writesStoppedMetric       = "milo_storage_writes_stopped"
	leaseWritesStoppedMetric  = "milo_storage_lease_writes_stopped"
	infoMetric                = "milo_storage_info"
)

// PodServers reads the storage state of a Deployment's API servers from
// each pod's metrics.
type PodServers struct {
	Reader client.Reader
	// Port is the servers' secure port, where they serve /metrics.
	Port int
	// Client verifies the servers' certificate, which names them by Service
	// rather than pod IP.
	Client *http.Client
	// Token authenticates to the metrics endpoints when set.
	Token string
}

var _ Servers = PodServers{}

func (s PodServers) States(ctx context.Context, deployment types.NamespacedName) ([]ServerState, error) {
	d := &appsv1.Deployment{}
	if err := s.Reader.Get(ctx, deployment, d); err != nil {
		return nil, err
	}
	pods := &corev1.PodList{}
	if err := s.Reader.List(ctx, pods, client.InNamespace(d.Namespace), client.MatchingLabels(d.Spec.Selector.MatchLabels)); err != nil {
		return nil, err
	}
	states := make([]ServerState, 0, len(pods.Items))
	for _, pod := range pods.Items {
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
	d := &appsv1.Deployment{}
	if err := s.Reader.Get(ctx, deployment, d); err != nil {
		return nil, err
	}
	pods := &corev1.PodList{}
	if err := s.Reader.List(ctx, pods, client.InNamespace(d.Namespace), client.MatchingLabels(d.Spec.Selector.MatchLabels)); err != nil {
		return nil, err
	}
	var listening []string
	for _, pod := range pods.Items {
		if !stoppedListening(ctx, &pod, s.Port) {
			listening = append(listening, pod.Name)
		}
	}
	return listening, nil
}

// stoppedListening reports whether pod is shutting down and takes no new
// request: it no longer runs, or its port refuses connections. A server
// closes its port for good once its shutdown delay ends. Any other answer,
// a timeout included, leaves it listening.
func stoppedListening(ctx context.Context, pod *corev1.Pod, port int) bool {
	if pod.DeletionTimestamp == nil {
		return false
	}
	if pod.Status.Phase != corev1.PodRunning || pod.Status.PodIP == "" {
		return true
	}
	dialer := net.Dialer{Timeout: time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(pod.Status.PodIP, strconv.Itoa(port)))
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
	if s.Token != "" {
		req.Header.Set("Authorization", "Bearer "+s.Token)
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
	var metrics [7]*dto.Metric
	for i, name := range []string{readOnlyMetric, writesInFlightMetric, leaseWritesMetric, leaseWritesInFlightMetric, infoMetric, writesStoppedMetric, leaseWritesStoppedMetric} {
		f, ok := families[name]
		if !ok || len(f.GetMetric()) != 1 {
			return ServerState{}, fmt.Errorf("%s doesn't report %s; it runs a version without read-only mode", url, name)
		}
		metrics[i] = f.GetMetric()[0]
	}
	value := func(m *dto.Metric) float64 { return m.GetGauge().GetValue() }
	info := metrics[4]
	state := ServerState{
		Name:                url,
		ReadOnly:            value(metrics[0]) == 1,
		WritesInFlight:      int64(value(metrics[1])),
		LeaseWrites:         value(metrics[2]) == 1,
		LeaseWritesInFlight: int64(value(metrics[3])),
		WritesStopped:       value(metrics[5]) == 1,
		LeaseWritesStopped:  value(metrics[6]) == 1,
	}
	for _, l := range info.GetLabel() {
		switch l.GetName() {
		case "version":
			state.Version = l.GetValue()
		case "etcd_prefix":
			state.EtcdPrefix = l.GetValue()
		case "storage":
			state.Storage = l.GetValue()
		}
	}
	return state, nil
}
