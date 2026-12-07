CREATE TABLE IF NOT EXISTS sandbox_accounts (
    id TEXT PRIMARY KEY,
    provider TEXT NOT NULL,
    name TEXT NOT NULL UNIQUE,
    account_label TEXT,
    config_json TEXT NOT NULL DEFAULT '{}',
    sealed_api_key BLOB,
    created_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS sandbox_templates (
    id TEXT PRIMARY KEY,
    account_id TEXT NOT NULL REFERENCES sandbox_accounts(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    is_base INTEGER NOT NULL DEFAULT 0,
    provider_template_id TEXT,
    source_json TEXT NOT NULL,
    status TEXT NOT NULL,
    output TEXT NOT NULL DEFAULT '',
    error TEXT,
    created_at INTEGER NOT NULL,
    finished_at INTEGER,
    UNIQUE(account_id, name)
);

CREATE TABLE IF NOT EXISTS machines (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL UNIQUE,
    kind TEXT NOT NULL,
    enrolled INTEGER NOT NULL DEFAULT 0,
    public_key BLOB,
    enrol_token_hash TEXT NOT NULL DEFAULT '',
    enrol_expires_at INTEGER,
    online INTEGER NOT NULL DEFAULT 0,
    os TEXT,
    arch TEXT,
    home TEXT,
    hostname TEXT,
    version TEXT,
    sandbox_account_id TEXT,
    sandbox_json TEXT,
    created_at INTEGER NOT NULL,
    enrolled_at INTEGER,
    last_seen_at INTEGER,
    last_activity_at INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_machines_kind ON machines(kind);
CREATE INDEX IF NOT EXISTS idx_machines_sandbox_account ON machines(sandbox_account_id);

CREATE TABLE IF NOT EXISTS machine_command_counters (
    machine_id TEXT PRIMARY KEY REFERENCES machines(id) ON DELETE CASCADE,
    seq INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS machine_commands (
    id TEXT NOT NULL,
    machine_id TEXT NOT NULL REFERENCES machines(id) ON DELETE CASCADE,
    command TEXT NOT NULL,
    cwd TEXT NOT NULL DEFAULT '',
    timeout INTEGER NOT NULL DEFAULT 0,
    status TEXT NOT NULL,
    exit_code INTEGER,
    stopped_by TEXT NOT NULL DEFAULT '',
    ran_ms INTEGER NOT NULL DEFAULT 0,
    bytes INTEGER NOT NULL DEFAULT 0,
    lines INTEGER NOT NULL DEFAULT 0,
    tail TEXT NOT NULL DEFAULT '',
    log TEXT NOT NULL DEFAULT '',
    error TEXT NOT NULL DEFAULT '',
    images_json TEXT,
    started_at INTEGER NOT NULL,
    ended_at INTEGER,
    PRIMARY KEY(machine_id, id)
);

CREATE INDEX IF NOT EXISTS idx_machine_commands_started ON machine_commands(machine_id, started_at DESC, id DESC);
