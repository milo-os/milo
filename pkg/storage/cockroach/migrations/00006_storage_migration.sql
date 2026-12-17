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
--   - imported_from, the etcd cluster and prefix the import came from, which
--     a move back has to write to.
--   - imported_by, the storage migration that imports, set before its first
--     object, so its abort removes only its own import.
-- etcd_import_revision_floor stays, and imports and resets keep its floor
-- the same, so a binary from before reads the right floor after a rollback.
-- A later migration drops it.
CREATE TABLE storage_migration (
    singleton BOOL PRIMARY KEY DEFAULT true CHECK (singleton),
    database_id UUID NOT NULL DEFAULT gen_random_uuid(),
    revision_before_first_write INT8 NULL CHECK (revision_before_first_write > 0),
    frozen_revision INT8 NULL
        CHECK (frozen_revision > 0 AND frozen_revision < revision_before_first_write),
    imported_from STRING NULL,
    imported_by STRING NULL
);
INSERT INTO storage_migration (revision_before_first_write)
    SELECT max(revision_before_first_write) FROM etcd_import_revision_floor;

-- +goose Down
DROP TABLE storage_migration;
