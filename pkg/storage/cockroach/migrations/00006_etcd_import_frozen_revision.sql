-- +goose Up
-- The etcd revision an import copied at, when every write but a Lease's had
-- stopped there for good. A watch resuming from it up to the floor continues
-- from the floor: no object changed in between, and the Lease sync writes the
-- Leases' changes above the floor. Without it, such a watch gets 410 Gone.
ALTER TABLE etcd_import_revision_floor ADD COLUMN frozen_revision INT8 NULL
    CHECK (frozen_revision > 0 AND frozen_revision < revision_before_first_write);

-- +goose Down
ALTER TABLE etcd_import_revision_floor DROP COLUMN frozen_revision;
