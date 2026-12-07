CREATE TABLE IF NOT EXISTS code_scripts (
    actor_id     TEXT NOT NULL REFERENCES actors(id) ON DELETE CASCADE,
    script_key   TEXT NOT NULL,
    call_id      TEXT NOT NULL DEFAULT '',
    started_at   INTEGER NOT NULL,
    seed         INTEGER NOT NULL,
    catalog_json TEXT NOT NULL,
    PRIMARY KEY (actor_id, script_key)
);

CREATE INDEX IF NOT EXISTS idx_code_scripts_call ON code_scripts(actor_id, call_id);

CREATE TABLE IF NOT EXISTS code_script_calls (
    actor_id     TEXT NOT NULL,
    script_key   TEXT NOT NULL,
    call_id      INTEGER NOT NULL,
    name         TEXT NOT NULL,
    args_json    TEXT NOT NULL,
    retry_safe   INTEGER NOT NULL DEFAULT 0,
    started_at   INTEGER NOT NULL,
    done_seq     INTEGER NOT NULL DEFAULT 0,
    done_at      INTEGER NOT NULL DEFAULT 0,
    outcome_json TEXT,
    PRIMARY KEY (actor_id, script_key, call_id),
    FOREIGN KEY (actor_id, script_key) REFERENCES code_scripts(actor_id, script_key) ON DELETE CASCADE
);
