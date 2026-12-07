CREATE TABLE IF NOT EXISTS actor_pending_calls (
    actor_id TEXT NOT NULL REFERENCES actors(id) ON DELETE CASCADE,
    call_id TEXT NOT NULL,
    tool_name TEXT NOT NULL,
    args_json TEXT NOT NULL,
    retry_safe INTEGER NOT NULL DEFAULT 0,
    ordinal INTEGER NOT NULL,
    PRIMARY KEY(actor_id, call_id)
);

CREATE TABLE IF NOT EXISTS actor_task_counters (
    actor_id TEXT NOT NULL REFERENCES actors(id) ON DELETE CASCADE,
    prefix TEXT NOT NULL,
    seq INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY(actor_id, prefix)
);

CREATE TABLE IF NOT EXISTS actor_tasks (
    id TEXT NOT NULL,
    actor_id TEXT NOT NULL REFERENCES actors(id) ON DELETE CASCADE,
    kind TEXT NOT NULL,
    label TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL,
    spec_json TEXT,
    result_json TEXT,
    logs TEXT NOT NULL DEFAULT '',
    error TEXT NOT NULL DEFAULT '',
    runs INTEGER NOT NULL DEFAULT 0,
    max_runs INTEGER NOT NULL DEFAULT 0,
    next_run_at INTEGER,
    consecutive_errors INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    PRIMARY KEY(actor_id, id)
);

CREATE INDEX IF NOT EXISTS idx_actor_tasks_due ON actor_tasks(kind, status, next_run_at);

CREATE TABLE IF NOT EXISTS actor_compactions (
    id TEXT PRIMARY KEY,
    actor_id TEXT NOT NULL REFERENCES actors(id) ON DELETE CASCADE,
    at_seq INTEGER NOT NULL,
    kind TEXT NOT NULL,
    replacement_json TEXT NOT NULL,
    keep_from_seq INTEGER NOT NULL,
    created_at INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_actor_compactions_actor ON actor_compactions(actor_id, at_seq DESC, created_at DESC);

CREATE TABLE IF NOT EXISTS server_settings (
    key TEXT PRIMARY KEY,
    value_json TEXT NOT NULL,
    sealed_secret BLOB,
    updated_at INTEGER NOT NULL
);
