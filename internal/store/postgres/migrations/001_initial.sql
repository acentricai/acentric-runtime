-- Native PostgreSQL schema for Acentric Runtime ([SRV-031]).

CREATE TABLE IF NOT EXISTS owner (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    email TEXT NOT NULL,
    password_hash TEXT NOT NULL,
    created_at BIGINT NOT NULL
);

CREATE TABLE IF NOT EXISTS sessions (
    id TEXT PRIMARY KEY,
    token_hash TEXT NOT NULL UNIQUE,
    created_at BIGINT NOT NULL,
    expires_at BIGINT NOT NULL,
    last_used_at BIGINT
);

CREATE INDEX IF NOT EXISTS idx_sessions_expires_at ON sessions(expires_at);

CREATE TABLE IF NOT EXISTS api_keys (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    prefix TEXT NOT NULL,
    token_hash TEXT NOT NULL UNIQUE,
    scope_json TEXT NOT NULL,
    permissions_json TEXT NOT NULL,
    expires_at BIGINT,
    last_used_at BIGINT,
    created_at BIGINT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_api_keys_created_id ON api_keys(created_at DESC, id DESC);

CREATE TABLE IF NOT EXISTS accounts (
    id TEXT PRIMARY KEY,
    provider TEXT NOT NULL,
    name TEXT NOT NULL UNIQUE,
    credential TEXT NOT NULL,
    sealed_credential BYTEA NOT NULL,
    base_url TEXT,
    signin_email TEXT,
    signin_signed_out TEXT NOT NULL DEFAULT '',
    is_default INTEGER NOT NULL DEFAULT 0,
    created_at BIGINT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_accounts_provider_created ON accounts(provider, created_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_accounts_created_id ON accounts(created_at DESC, id DESC);

CREATE TABLE IF NOT EXISTS agents (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL UNIQUE,
    active_version INTEGER NOT NULL,
    active_deployment_id TEXT NOT NULL,
    latest_version INTEGER NOT NULL,
    latest_deployment_id TEXT NOT NULL,
    created_at BIGINT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_agents_created_id ON agents(created_at DESC, id DESC);

CREATE TABLE IF NOT EXISTS deployments (
    id TEXT PRIMARY KEY,
    agent_id TEXT NOT NULL REFERENCES agents(id) ON DELETE CASCADE,
    version INTEGER NOT NULL,
    hash TEXT NOT NULL,
    blob_digest TEXT NOT NULL,
    manifest_json TEXT NOT NULL,
    definition_json TEXT NOT NULL,
    created_at BIGINT NOT NULL,
    UNIQUE(agent_id, version)
);

CREATE INDEX IF NOT EXISTS idx_deployments_agent_ver ON deployments(agent_id, version DESC);

CREATE TABLE IF NOT EXISTS agent_secrets (
    agent_id TEXT NOT NULL REFERENCES agents(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    sealed_value BYTEA NOT NULL,
    updated_at BIGINT NOT NULL,
    PRIMARY KEY(agent_id, name)
);

CREATE TABLE IF NOT EXISTS actors (
    id TEXT PRIMARY KEY,
    name TEXT,
    external_id TEXT,
    agent_id TEXT NOT NULL REFERENCES agents(id) ON DELETE CASCADE,
    deployment_id TEXT NOT NULL,
    deployment_version INTEGER NOT NULL,
    pinned INTEGER NOT NULL DEFAULT 0,
    behind_json TEXT,
    model_provider TEXT NOT NULL,
    model_id TEXT NOT NULL,
    model_reasoning TEXT NOT NULL,
    accounts_json TEXT NOT NULL DEFAULT '{}',
    configuration_json TEXT,
    cached_instructions TEXT NOT NULL DEFAULT '',
    machine_id TEXT,
    machine_cwd TEXT,
    parent_id TEXT REFERENCES actors(id) ON DELETE CASCADE,
    parent_name TEXT,
    status TEXT NOT NULL DEFAULT 'idle',
    last_turn_json TEXT,
    epoch BIGINT NOT NULL DEFAULT 1,
    created_at BIGINT NOT NULL,
    archived_at BIGINT,
    CONSTRAINT actors_agent_name_unique UNIQUE(agent_id, name),
    CONSTRAINT actors_agent_external_id_unique UNIQUE(agent_id, external_id)
);

CREATE INDEX IF NOT EXISTS idx_actors_created_id ON actors(created_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_actors_agent_status ON actors(agent_id, status);
CREATE INDEX IF NOT EXISTS idx_actors_parent ON actors(parent_id);

CREATE TABLE IF NOT EXISTS actor_secrets (
    actor_id TEXT NOT NULL REFERENCES actors(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    sealed_value BYTEA NOT NULL,
    updated_at BIGINT NOT NULL,
    PRIMARY KEY(actor_id, name)
);

CREATE TABLE IF NOT EXISTS actor_mcps (
    actor_id TEXT NOT NULL REFERENCES actors(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    url TEXT NOT NULL,
    description TEXT,
    header_names_json TEXT NOT NULL DEFAULT '[]',
    sealed_headers BYTEA,
    updated_at BIGINT NOT NULL,
    PRIMARY KEY(actor_id, name)
);

CREATE TABLE IF NOT EXISTS actor_env (
    actor_id TEXT NOT NULL REFERENCES actors(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    sealed_value BYTEA NOT NULL,
    updated_at BIGINT NOT NULL,
    PRIMARY KEY(actor_id, name)
);

CREATE TABLE IF NOT EXISTS actor_inputs (
    id TEXT PRIMARY KEY,
    actor_id TEXT NOT NULL REFERENCES actors(id) ON DELETE CASCADE,
    type TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    external_id TEXT,
    status TEXT NOT NULL DEFAULT 'pending',
    created_at BIGINT NOT NULL,
    delivered_at BIGINT,
    UNIQUE(actor_id, external_id)
);

CREATE INDEX IF NOT EXISTS idx_actor_inputs_actor_created ON actor_inputs(actor_id, created_at DESC, id DESC);

CREATE TABLE IF NOT EXISTS actor_messages (
    actor_id TEXT NOT NULL REFERENCES actors(id) ON DELETE CASCADE,
    seq BIGINT NOT NULL,
    role TEXT NOT NULL,
    data_json TEXT NOT NULL,
    created_at BIGINT NOT NULL,
    PRIMARY KEY(actor_id, seq)
);

CREATE TABLE IF NOT EXISTS actor_store (
    actor_id TEXT NOT NULL REFERENCES actors(id) ON DELETE CASCADE,
    key TEXT NOT NULL,
    value_json TEXT NOT NULL,
    updated_at BIGINT NOT NULL,
    PRIMARY KEY(actor_id, key)
);

CREATE TABLE IF NOT EXISTS actor_blobs (
    actor_id TEXT NOT NULL REFERENCES actors(id) ON DELETE CASCADE,
    digest TEXT NOT NULL,
    media_type TEXT NOT NULL DEFAULT 'application/octet-stream',
    size BIGINT NOT NULL DEFAULT 0,
    PRIMARY KEY(actor_id, digest)
);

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
    seq BIGINT NOT NULL DEFAULT 0,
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
    next_run_at BIGINT,
    consecutive_errors INTEGER NOT NULL DEFAULT 0,
    created_at BIGINT NOT NULL,
    updated_at BIGINT NOT NULL,
    PRIMARY KEY(actor_id, id)
);

CREATE INDEX IF NOT EXISTS idx_actor_tasks_due ON actor_tasks(kind, status, next_run_at);

CREATE TABLE IF NOT EXISTS actor_compactions (
    id TEXT PRIMARY KEY,
    actor_id TEXT NOT NULL REFERENCES actors(id) ON DELETE CASCADE,
    at_seq BIGINT NOT NULL,
    kind TEXT NOT NULL,
    replacement_json TEXT NOT NULL,
    keep_from_seq BIGINT NOT NULL,
    created_at BIGINT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_actor_compactions_actor ON actor_compactions(actor_id, at_seq DESC, created_at DESC);

CREATE TABLE IF NOT EXISTS server_settings (
    key TEXT PRIMARY KEY,
    value_json TEXT NOT NULL,
    sealed_secret BYTEA,
    updated_at BIGINT NOT NULL
);

CREATE TABLE IF NOT EXISTS sandbox_accounts (
    id TEXT PRIMARY KEY,
    provider TEXT NOT NULL,
    name TEXT NOT NULL UNIQUE,
    account_label TEXT,
    config_json TEXT NOT NULL DEFAULT '{}',
    sealed_api_key BYTEA,
    created_at BIGINT NOT NULL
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
    created_at BIGINT NOT NULL,
    finished_at BIGINT,
    UNIQUE(account_id, name)
);

CREATE TABLE IF NOT EXISTS machines (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL UNIQUE,
    kind TEXT NOT NULL,
    enrolled INTEGER NOT NULL DEFAULT 0,
    public_key BYTEA,
    enrol_token_hash TEXT NOT NULL DEFAULT '',
    enrol_expires_at BIGINT,
    online INTEGER NOT NULL DEFAULT 0,
    os TEXT,
    arch TEXT,
    home TEXT,
    hostname TEXT,
    version TEXT,
    sandbox_account_id TEXT,
    sandbox_json TEXT,
    created_at BIGINT NOT NULL,
    enrolled_at BIGINT,
    last_seen_at BIGINT,
    last_activity_at BIGINT NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_machines_kind ON machines(kind);
CREATE INDEX IF NOT EXISTS idx_machines_sandbox_account ON machines(sandbox_account_id);

CREATE TABLE IF NOT EXISTS machine_command_counters (
    machine_id TEXT PRIMARY KEY REFERENCES machines(id) ON DELETE CASCADE,
    seq BIGINT NOT NULL DEFAULT 0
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
    ran_ms BIGINT NOT NULL DEFAULT 0,
    bytes BIGINT NOT NULL DEFAULT 0,
    lines INTEGER NOT NULL DEFAULT 0,
    tail TEXT NOT NULL DEFAULT '',
    log TEXT NOT NULL DEFAULT '',
    error TEXT NOT NULL DEFAULT '',
    images_json TEXT,
    started_at BIGINT NOT NULL,
    ended_at BIGINT,
    PRIMARY KEY(machine_id, id)
);

CREATE INDEX IF NOT EXISTS idx_machine_commands_started ON machine_commands(machine_id, started_at DESC, id DESC);

CREATE TABLE IF NOT EXISTS usage_calls (
    seq           BIGSERIAL PRIMARY KEY,
    id            TEXT NOT NULL UNIQUE,
    actor_id      TEXT NOT NULL,
    root_actor_id TEXT NOT NULL,
    agent_id      TEXT NOT NULL,
    version       INTEGER NOT NULL,
    account_id    TEXT NOT NULL,
    provider      TEXT NOT NULL,
    model         TEXT NOT NULL,
    kind          TEXT NOT NULL,
    failed        INTEGER NOT NULL DEFAULT 0,
    failure       TEXT,
    total_input   BIGINT NOT NULL DEFAULT 0,
    input_tokens  BIGINT NOT NULL DEFAULT 0,
    cached_input  BIGINT NOT NULL DEFAULT 0,
    cache_write   BIGINT NOT NULL DEFAULT 0,
    output_tokens BIGINT NOT NULL DEFAULT 0,
    reasoning     BIGINT NOT NULL DEFAULT 0,
    web_searches  INTEGER NOT NULL DEFAULT 0,
    cost          DOUBLE PRECISION,
    cost_source   TEXT,
    duration_ms   BIGINT NOT NULL DEFAULT 0,
    at            BIGINT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_usage_at ON usage_calls(at DESC, seq DESC);
CREATE INDEX IF NOT EXISTS idx_usage_actor ON usage_calls(actor_id, at DESC);
CREATE INDEX IF NOT EXISTS idx_usage_root ON usage_calls(root_actor_id, at DESC);
CREATE INDEX IF NOT EXISTS idx_usage_agent ON usage_calls(agent_id, at DESC);

CREATE TABLE IF NOT EXISTS audit_events (
    seq            BIGSERIAL PRIMARY KEY,
    id             TEXT NOT NULL UNIQUE,
    at             BIGINT NOT NULL,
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
    s3_sealed_secret  BYTEA,
    cron              TEXT NOT NULL DEFAULT '',
    tz                TEXT NOT NULL DEFAULT '',
    retention         INTEGER NOT NULL DEFAULT 0,
    updated_at        BIGINT NOT NULL
);

CREATE TABLE IF NOT EXISTS backups (
    seq         BIGSERIAL PRIMARY KEY,
    id          TEXT NOT NULL UNIQUE,
    destination TEXT NOT NULL,
    location    TEXT NOT NULL,
    status      TEXT NOT NULL,
    size_bytes  BIGINT NOT NULL DEFAULT 0,
    sha256      TEXT NOT NULL DEFAULT '',
    error       TEXT,
    started_at  BIGINT NOT NULL,
    finished_at BIGINT
);

CREATE TABLE IF NOT EXISTS update_state (
    id            INTEGER PRIMARY KEY CHECK (id = 1),
    checked_at    BIGINT,
    releases_json TEXT NOT NULL DEFAULT '[]',
    request_json  TEXT
);

CREATE TABLE IF NOT EXISTS actor_stopping (
    actor_id   TEXT PRIMARY KEY,
    created_at BIGINT NOT NULL
);
