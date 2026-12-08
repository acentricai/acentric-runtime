-- The server's own backups are a folder's, not the database's: what was taken is read from it.
-- What is kept is how they are taken, as set through the API in place of the environment's.
DROP TABLE IF EXISTS backups;
DROP TABLE IF EXISTS backup_settings;
CREATE TABLE backup_settings (
    id                   INTEGER PRIMARY KEY CHECK (id = 1),
    enabled              INTEGER NOT NULL,
    every_ms             INTEGER NOT NULL,
    keep                 INTEGER NOT NULL,
    bucket_url           TEXT NOT NULL DEFAULT '',
    bucket_endpoint      TEXT NOT NULL DEFAULT '',
    bucket_region        TEXT NOT NULL DEFAULT '',
    bucket_access_key_id TEXT NOT NULL DEFAULT '',
    bucket_sealed_secret BLOB,
    changed_at           INTEGER NOT NULL,
    changed_by           TEXT NOT NULL DEFAULT ''
);
