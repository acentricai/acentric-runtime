CREATE TABLE IF NOT EXISTS usage_calls (
    seq          INTEGER PRIMARY KEY AUTOINCREMENT,
    id           TEXT NOT NULL UNIQUE,
    actor_id     TEXT NOT NULL,
    root_actor_id TEXT NOT NULL,
    agent_id     TEXT NOT NULL,
    version      INTEGER NOT NULL,
    account_id   TEXT NOT NULL,
    provider     TEXT NOT NULL,
    model        TEXT NOT NULL,
    kind         TEXT NOT NULL,
    failed       INTEGER NOT NULL DEFAULT 0,
    failure      TEXT,
    total_input  INTEGER NOT NULL DEFAULT 0,
    input_tokens INTEGER NOT NULL DEFAULT 0,
    cached_input INTEGER NOT NULL DEFAULT 0,
    cache_write  INTEGER NOT NULL DEFAULT 0,
    output_tokens INTEGER NOT NULL DEFAULT 0,
    reasoning    INTEGER NOT NULL DEFAULT 0,
    web_searches INTEGER NOT NULL DEFAULT 0,
    cost         REAL,
    cost_source  TEXT,
    duration_ms  INTEGER NOT NULL DEFAULT 0,
    at           INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_usage_at ON usage_calls(at DESC, seq DESC);
CREATE INDEX IF NOT EXISTS idx_usage_actor ON usage_calls(actor_id, at DESC);
CREATE INDEX IF NOT EXISTS idx_usage_root ON usage_calls(root_actor_id, at DESC);
CREATE INDEX IF NOT EXISTS idx_usage_agent ON usage_calls(agent_id, at DESC);

CREATE TABLE IF NOT EXISTS audit_events (
    seq            INTEGER PRIMARY KEY AUTOINCREMENT,
    id             TEXT NOT NULL UNIQUE,
    at             INTEGER NOT NULL,
    principal_json TEXT NOT NULL,
    action         TEXT NOT NULL,
    resource_type  TEXT NOT NULL,
    resource_id    TEXT NOT NULL,
    resource_name  TEXT NOT NULL DEFAULT '',
    details_json   TEXT
);

CREATE INDEX IF NOT EXISTS idx_audit_at ON audit_events(seq DESC);
CREATE INDEX IF NOT EXISTS idx_audit_action ON audit_events(action, seq DESC);
CREATE INDEX IF NOT EXISTS idx_audit_resource ON audit_events(resource_id, seq DESC);

CREATE TABLE IF NOT EXISTS backup_settings (
    id                INTEGER PRIMARY KEY CHECK (id = 1),
    destination       TEXT NOT NULL,
    local_dir         TEXT NOT NULL DEFAULT '',
    s3_endpoint       TEXT NOT NULL DEFAULT '',
    s3_region         TEXT NOT NULL DEFAULT '',
    s3_bucket         TEXT NOT NULL DEFAULT '',
    s3_prefix         TEXT NOT NULL DEFAULT '',
    s3_access_key_id  TEXT NOT NULL DEFAULT '',
    s3_sealed_secret  BLOB,
    cron              TEXT NOT NULL DEFAULT '',
    tz                TEXT NOT NULL DEFAULT '',
    retention         INTEGER NOT NULL DEFAULT 0,
    updated_at        INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS backups (
    seq         INTEGER PRIMARY KEY AUTOINCREMENT,
    id          TEXT NOT NULL UNIQUE,
    destination TEXT NOT NULL,
    location    TEXT NOT NULL,
    status      TEXT NOT NULL,
    size_bytes  INTEGER NOT NULL DEFAULT 0,
    sha256      TEXT NOT NULL DEFAULT '',
    error       TEXT,
    started_at  INTEGER NOT NULL,
    finished_at INTEGER
);

CREATE TABLE IF NOT EXISTS update_state (
    id            INTEGER PRIMARY KEY CHECK (id = 1),
    checked_at    INTEGER,
    releases_json TEXT NOT NULL DEFAULT '[]',
    request_json  TEXT
);
