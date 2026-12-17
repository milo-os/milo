-- +goose Up
-- What storage migrations between etcd and this database need, in one row:
--   - database_id, made once, by which a migration tells whether its cutover
--     and the API servers reach the same database.
--   - revision_before_first_write, every project's revision before its first
--     write, set once by an import from etcd, above every etcd revision a
--     client can hold. Without it, that revision is 1.
--   - frozen_revision, the etcd revision the import copied at, when every
--     write but a Lease's had stopped there for good. A watch resuming from it
--     up to the floor continues from the floor: no object changed in between,
--     and the Lease sync writes the Leases' changes above the floor. Without
--     it, such a watch gets 410 Gone.
CREATE TABLE storage_migration (
    singleton BOOL PRIMARY KEY DEFAULT true CHECK (singleton),
    database_id UUID NOT NULL DEFAULT gen_random_uuid(),
    revision_before_first_write INT8 NULL CHECK (revision_before_first_write > 0),
    frozen_revision INT8 NULL
        CHECK (frozen_revision > 0 AND frozen_revision < revision_before_first_write)
);
INSERT INTO storage_migration (revision_before_first_write)
    SELECT max(revision_before_first_write) FROM etcd_import_revision_floor;
DROP TABLE etcd_import_revision_floor;

-- +goose Down
CREATE TABLE etcd_import_revision_floor (
    revision_before_first_write INT8 PRIMARY KEY CHECK (revision_before_first_write > 0)
);
INSERT INTO etcd_import_revision_floor
    SELECT revision_before_first_write FROM storage_migration WHERE revision_before_first_write IS NOT NULL;
DROP TABLE storage_migration;
