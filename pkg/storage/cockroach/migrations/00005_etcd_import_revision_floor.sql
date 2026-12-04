-- +goose Up
-- Every project's revision before its first write, set once by an import
-- from etcd, above every etcd revision a client can hold. Without a row, it
-- is 1.
CREATE TABLE etcd_import_revision_floor (
    revision_before_first_write INT8 PRIMARY KEY CHECK (revision_before_first_write > 0)
);

-- +goose Down
DROP TABLE etcd_import_revision_floor;
