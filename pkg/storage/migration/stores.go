package migration

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"time"

	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	clientv3 "go.etcd.io/etcd/client/v3"

	"go.miloapis.com/milo/pkg/storage/cockroach"
)

// EtcdToCockroachDB are the stores of a move from etcd to CockroachDB.
type EtcdToCockroachDB struct {
	Etcd   *clientv3.Client
	Layout EtcdLayout
	// DSN is the CockroachDB database's connection string.
	DSN string
	// AllowUnlicensed lets the move run with an unlicensed CockroachDB, as a
	// rehearsal may.
	AllowUnlicensed bool

	// id is the database's identity, and by the move's, once Bind recorded
	// them.
	id, by string
}

var _ Stores = EtcdToCockroachDB{}

func (s EtcdToCockroachDB) Bind(ids StorageIDs, by string) Stores {
	s.id, s.by = ids.Destination, by
	return s
}

// db is the database, checked on each connection once Bind ran.
func (s EtcdToCockroachDB) db() cockroach.Database { return cockroach.Database{DSN: s.DSN, ID: s.id} }

func (s EtcdToCockroachDB) SourceRevision(ctx context.Context, _ LeaseCut) (int64, error) {
	return EtcdRevision(ctx, s.Etcd)
}

func (s EtcdToCockroachDB) PassDestination(ctx context.Context) error {
	highest, err := cockroach.HighestRevision(ctx, s.db(), nil)
	if err != nil {
		return err
	}
	// The gap is the Lease writes the destination took, so the raise never
	// reaches a compaction, which would end every watch on etcd.
	return RaiseEtcdRevision(ctx, s.Etcd, highest+1, RaiseOptions{Workers: 8})
}

func (s EtcdToCockroachDB) ImportedFloor(ctx context.Context) (int64, bool, error) {
	return cockroach.ImportedRevisionFloor(ctx, s.db())
}

func (s EtcdToCockroachDB) Import(ctx context.Context, rev, floor int64, ids StorageIDs) error {
	if err := checkEtcd(ctx, s.Etcd, s.Layout, ids.Source); err != nil {
		return err
	}
	return compacted(rev, cockroach.ImportFromEtcd(ctx, s.db(),
		cockroach.EtcdCopy{Revision: rev, Floor: floor, Frozen: true, Etcd: ids.Source, By: s.by}, ReadEtcd(ctx, s.Etcd, s.Layout, rev)))
}

func (s EtcdToCockroachDB) Compare(ctx context.Context, rev int64) (int, []Difference, error) {
	n, diffs, err := Compare(ReadEtcd(ctx, s.Etcd, s.Layout, rev), cockroach.ReadObjects(ctx, s.db()))
	return n, diffs, compacted(rev, err)
}

// Preflight checks CockroachDB can take an import, and reads every object
// under the layout from etcd, which fails on a key attached to a lease and
// shows how long the copy will read for.
func (s EtcdToCockroachDB) Preflight(ctx context.Context, _ int64) (string, error) {
	license, err := checkLicense(ctx, s.DSN, s.AllowUnlicensed)
	if err != nil {
		return "", err
	}
	if err := cockroach.CheckImportTarget(ctx, s.db(), s.by); err != nil {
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
	return fmt.Sprintf("etcd holds %d objects, read in %s; CockroachDB is empty", n, took) + license, nil
}

// checkLicense fails unless the CockroachDB cluster behind dsn has a license,
// since an unlicensed one is throttled to a handful of transactions at once a
// week after it starts, or allowUnlicensed. It says, after a separator, when
// the move runs unlicensed or can't tell.
func checkLicense(ctx context.Context, dsn string, allowUnlicensed bool) (string, error) {
	licensed, known, err := cockroach.Licensed(ctx, dsn)
	if err != nil {
		return "", err
	}
	return licenseVerdict(licensed, known, allowUnlicensed)
}

// licenseVerdict is checkLicense's answer for what the cluster reported.
func licenseVerdict(licensed, known, allowUnlicensed bool) (string, error) {
	switch {
	case !known:
		return "; can't tell whether CockroachDB has a license, which takes the VIEWCLUSTERSETTING privilege", nil
	case licensed:
		return "", nil
	case allowUnlicensed:
		return "; CockroachDB has no license", nil
	}
	return "", needsOperator("CockroachDB has no license, so it can be throttled during the move; add one, or pass --allow-unlicensed-cockroachdb to rehearse")
}

func (s EtcdToCockroachDB) Identities(ctx context.Context) (StorageIDs, error) {
	source, err := EtcdIdentity(ctx, s.Etcd, s.Layout)
	if err != nil {
		return StorageIDs{}, err
	}
	destination, err := cockroach.DatabaseIdentity(ctx, s.DSN)
	return StorageIDs{source, destination}, err
}

// Confirm finds nothing to check: etcd's servers confirm the source at
// Preflight, before the copy writes to the destination.
func (s EtcdToCockroachDB) Confirm(context.Context, StorageIDs) error { return nil }

func (s EtcdToCockroachDB) SourceChanges(ctx context.Context) ([]string, error) {
	return etcdChangesSinceCopy(ctx, s.Etcd, s.Layout, cockroach.ReadKeys(ctx, s.db()))
}

func (s EtcdToCockroachDB) PresyncLeases(ctx context.Context) (LeaseCut, error) {
	leases, rev, err := readEtcdLeases(ctx, s.Etcd, s.Layout)
	if err != nil {
		return LeaseCut{}, err
	}
	if err := syncLeasesToCockroach(ctx, s.db(), leases); err != nil {
		return LeaseCut{}, err
	}
	projects, err := cockroach.Projects(ctx, s.db())
	return LeaseCut{leases: leases, rev: rev, projects: projects}, err
}

// SyncLeaseChanges watches etcd from the cut's revision, so it reads only what
// changed.
func (s EtcdToCockroachDB) SyncLeaseChanges(ctx context.Context, cut LeaseCut) error {
	changes, err := etcdLeaseChanges(ctx, s.Etcd, s.Layout, cut.rev)
	if err != nil {
		return err
	}
	leases, puts, deletes := applyLeaseChanges(cut.leases, changes)
	return writeCockroachLeases(ctx, s.db(), cut.projects, leases, puts, deletes)
}

func (s EtcdToCockroachDB) SyncLeasesToSource(ctx context.Context) error {
	leases, err := readCockroachLeases(ctx, s.db(), nil)
	if err != nil {
		return err
	}
	return syncLeasesToEtcd(ctx, s.Etcd, s.Layout, leases)
}

func (s EtcdToCockroachDB) Reset(ctx context.Context, ids StorageIDs) error {
	err := cockroach.ResetImport(ctx, s.db(), s.by)
	if errors.Is(err, cockroach.ErrRefused) {
		return needsOperator("remove the import from CockroachDB: %v; milo cutover reset-cockroachdb empties it", err)
	}
	if err != nil {
		return fmt.Errorf("remove the import from CockroachDB: %w", err)
	}
	return nil
}

// Finish removes the marker a finished move back left in etcd, which would
// stop the next move back. The rest of etcd stays, as it was at the copy.
func (s EtcdToCockroachDB) Finish(ctx context.Context, ids StorageIDs) (string, error) {
	if err := checkEtcd(ctx, s.Etcd, s.Layout, ids.Source); err != nil {
		return "", err
	}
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
	// AllowUnlicensed lets the move run with an unlicensed CockroachDB, as a
	// rehearsal may.
	AllowUnlicensed bool

	// id is the database's identity, and by the move's, once Bind recorded
	// them.
	id, by string
}

var _ Stores = CockroachDBToEtcd{}

func (s CockroachDBToEtcd) Bind(ids StorageIDs, by string) Stores {
	s.id, s.by = ids.Source, by
	return s
}

// db is the database, checked on each connection once Bind ran.
func (s CockroachDBToEtcd) db() cockroach.Database { return cockroach.Database{DSN: s.DSN, ID: s.id} }

func (s CockroachDBToEtcd) SourceRevision(ctx context.Context, cut LeaseCut) (int64, error) {
	return cockroach.HighestRevision(ctx, s.db(), cut.projects)
}

func (s CockroachDBToEtcd) PassDestination(context.Context) error {
	return errors.New("a move from CockroachDB never goes back to it, since a read-only CockroachDB's revision never reaches the floor")
}

func (s CockroachDBToEtcd) ImportedFloor(ctx context.Context) (int64, bool, error) {
	m, ok, err := readMarker(ctx, s.Etcd)
	return m.Floor, ok, err
}

// Import raises etcd's revision to floor, so every object it writes gets a
// revision above any CockroachDB issued, mirrors CockroachDB's objects into
// etcd, compacts etcd, so a watch or read from before gets 410 Gone, then
// records that.
func (s CockroachDBToEtcd) Import(ctx context.Context, _, floor int64, ids StorageIDs) error {
	if err := checkEtcd(ctx, s.Etcd, s.Layout, ids.Destination); err != nil {
		return err
	}
	if err := RaiseEtcdRevision(ctx, s.Etcd, floor, s.Raise); err != nil {
		return err
	}
	if _, err := MirrorToEtcd(ctx, s.Etcd, s.Layout, cockroach.ReadObjects(ctx, s.db())); err != nil {
		return err
	}
	rev, err := EtcdRevision(ctx, s.Etcd)
	if err != nil {
		return err
	}
	// Compacting at the floor makes etcd refuse a watch resuming from a
	// CockroachDB revision, and keeps the mirror's writes and everything
	// after for etcd's other users. The marker comes last, since a copy that
	// has one never runs again.
	if err := compact(ctx, s.Etcd, floor); err != nil {
		return err
	}
	return writeMarker(ctx, s.Etcd, etcdMarker{Floor: floor, MirrorRevision: rev, By: s.by})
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
	n, diffs, err := CompareValues(cockroach.ReadObjects(ctx, s.db()), etcd)
	if err == nil && len(changed) > 0 {
		err = needsOperator("%d keys in etcd changed after the copy at revision %d, such as %s", len(changed), m.MirrorRevision, changed[0])
	}
	return n, diffs, err
}

// Preflight checks no CockroachDB object expires, since etcd would need a
// lease for it, that every object fits in one etcd request, that etcd holds
// no earlier copy, and that etcd's databases have room for the raise. Then it
// raises etcd's revision to buffer past CockroachDB's highest, while writes still
// work, so Copy only has to raise it as far as CockroachDB's revision moves
// until the freeze. It says how far it raised it.
func (s CockroachDBToEtcd) Preflight(ctx context.Context, buffer int64) (string, error) {
	license, err := checkLicense(ctx, s.DSN, s.AllowUnlicensed)
	if err != nil {
		return "", err
	}
	expiring, err := cockroach.ExpiringObjects(ctx, s.db())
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
	if err := checkDBSize(ctx, s.Etcd, s.Raise.MaxDBSize); err != nil {
		return "", err
	}
	highest, err := cockroach.HighestRevision(ctx, s.db(), nil)
	if err != nil {
		return "", err
	}
	rev, err := EtcdRevision(ctx, s.Etcd)
	if err != nil {
		return "", err
	}
	var largest largestObject
	n, took, err := timedCount(largest.track(s.Layout, cockroach.ReadObjects(ctx, s.db())))
	if err != nil {
		return "", err
	}
	if err := largest.check(); err != nil {
		return "", err
	}
	if err := RaiseEtcdRevision(ctx, s.Etcd, highest+buffer, s.Raise); err != nil {
		return "", err
	}
	raised, err := EtcdRevision(ctx, s.Etcd)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("CockroachDB holds %d objects, read in %s, the largest %d bytes; raised etcd's revision by %d to %d", n, took, largest.bytes, raised-rev, raised) + license, nil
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

func (s CockroachDBToEtcd) Identities(ctx context.Context) (StorageIDs, error) {
	source, err := cockroach.DatabaseIdentity(ctx, s.DSN)
	if err != nil {
		return StorageIDs{}, err
	}
	destination, err := EtcdIdentity(ctx, s.Etcd, s.Layout)
	return StorageIDs{source, destination}, err
}

// Confirm fails unless etcd is the one CockroachDB's objects came from, which
// the servers of the move from it confirmed, since no server confirms it
// before the copy writes to it.
func (s CockroachDBToEtcd) Confirm(ctx context.Context, ids StorageIDs) error {
	from, err := cockroach.ImportedFrom(ctx, s.db())
	switch {
	case err != nil:
		return err
	case from == "":
		return needsOperator("CockroachDB doesn't record the etcd its objects came from, so nothing confirms %s is where they go back to", ids.Destination)
	case from != ids.Destination:
		return needsOperator("CockroachDB's objects came from %s, and this cutover reaches %s; check its etcd flags", from, ids.Destination)
	}
	return nil
}

// SourceChanges finds none: CockroachDB-backed servers count a write as under
// way until its batch ends, so once they report none, nothing more lands.
func (s CockroachDBToEtcd) SourceChanges(context.Context) ([]string, error) {
	return nil, nil
}

func (s CockroachDBToEtcd) PresyncLeases(ctx context.Context) (LeaseCut, error) {
	projects, err := cockroach.Projects(ctx, s.db())
	if err != nil {
		return LeaseCut{}, err
	}
	leases, err := readCockroachLeases(ctx, s.db(), projects)
	if err != nil {
		return LeaseCut{}, err
	}
	return LeaseCut{leases: leases, projects: projects}, syncLeasesToEtcd(ctx, s.Etcd, s.Layout, leases)
}

// SyncLeaseChanges reads CockroachDB's Leases again, in one query, and writes
// into etcd only how they differ from the cut's.
func (s CockroachDBToEtcd) SyncLeaseChanges(ctx context.Context, cut LeaseCut) error {
	leases, err := readCockroachLeases(ctx, s.db(), cut.projects)
	if err != nil {
		return err
	}
	return syncLeaseChangesToEtcd(ctx, s.Etcd, s.Layout, cut, leases)
}

func (s CockroachDBToEtcd) SyncLeasesToSource(ctx context.Context) error {
	leases, _, err := readEtcdLeases(ctx, s.Etcd, s.Layout)
	if err != nil {
		return err
	}
	return syncLeasesToCockroach(ctx, s.db(), leases)
}

// Reset removes the marker of a copy into etcd. The copied objects stay, and a
// later copy writes over them.
func (s CockroachDBToEtcd) Reset(ctx context.Context, ids StorageIDs) error {
	if err := checkEtcd(ctx, s.Etcd, s.Layout, ids.Destination); err != nil {
		return err
	}
	m, ok, err := readMarker(ctx, s.Etcd)
	switch {
	case err != nil:
		return err
	case ok && m.By != s.by:
		return needsOperator("etcd holds the marker of another move back, by %q, which its own Finish removes", m.By)
	}
	_, err = removeMarker(ctx, s.Etcd)
	return err
}

// Finish empties CockroachDB, whose objects etcd now holds, so the next move
// from etcd can import into it, and removes the copy's marker from etcd,
// which would stop the next move back.
func (s CockroachDBToEtcd) Finish(ctx context.Context, ids StorageIDs) (string, error) {
	if err := checkEtcd(ctx, s.Etcd, s.Layout, ids.Destination); err != nil {
		return "", err
	}
	removed, err := cockroach.EmptyDatabase(ctx, s.db())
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
