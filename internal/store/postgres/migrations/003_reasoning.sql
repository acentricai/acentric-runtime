ALTER TABLE actor_compactions ADD COLUMN IF NOT EXISTS provider TEXT NOT NULL DEFAULT '';
ALTER TABLE actor_compactions ADD COLUMN IF NOT EXISTS account TEXT NOT NULL DEFAULT '';

CREATE TABLE IF NOT EXISTS actor_reasoning (
    actor_id       TEXT PRIMARY KEY REFERENCES actors(id) ON DELETE CASCADE,
    provider       TEXT NOT NULL DEFAULT '',
    account        TEXT NOT NULL DEFAULT '',
    fingerprint    TEXT NOT NULL DEFAULT '',
    reasoning_from BIGINT NOT NULL DEFAULT 0
);
