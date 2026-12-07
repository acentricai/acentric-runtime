CREATE TABLE IF NOT EXISTS agents (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL UNIQUE,
    active_version INTEGER NOT NULL,
    active_deployment_id TEXT NOT NULL,
    latest_version INTEGER NOT NULL,
    latest_deployment_id TEXT NOT NULL,
    created_at INTEGER NOT NULL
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
    created_at INTEGER NOT NULL,
    UNIQUE(agent_id, version)
);

CREATE INDEX IF NOT EXISTS idx_deployments_agent_ver ON deployments(agent_id, version DESC);

CREATE TABLE IF NOT EXISTS agent_secrets (
    agent_id TEXT NOT NULL REFERENCES agents(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    sealed_value BLOB NOT NULL,
    updated_at INTEGER NOT NULL,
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
    epoch INTEGER NOT NULL DEFAULT 1,
    created_at INTEGER NOT NULL,
    archived_at INTEGER,
    UNIQUE(agent_id, name),
    UNIQUE(agent_id, external_id)
);

CREATE INDEX IF NOT EXISTS idx_actors_created_id ON actors(created_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_actors_agent_status ON actors(agent_id, status);
CREATE INDEX IF NOT EXISTS idx_actors_parent ON actors(parent_id);

CREATE TABLE IF NOT EXISTS actor_secrets (
    actor_id TEXT NOT NULL REFERENCES actors(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    sealed_value BLOB NOT NULL,
    updated_at INTEGER NOT NULL,
    PRIMARY KEY(actor_id, name)
);

CREATE TABLE IF NOT EXISTS actor_mcps (
    actor_id TEXT NOT NULL REFERENCES actors(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    url TEXT NOT NULL,
    description TEXT,
    header_names_json TEXT NOT NULL DEFAULT '[]',
    sealed_headers BLOB,
    updated_at INTEGER NOT NULL,
    PRIMARY KEY(actor_id, name)
);

CREATE TABLE IF NOT EXISTS actor_env (
    actor_id TEXT NOT NULL REFERENCES actors(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    sealed_value BLOB NOT NULL,
    updated_at INTEGER NOT NULL,
    PRIMARY KEY(actor_id, name)
);

CREATE TABLE IF NOT EXISTS actor_inputs (
    id TEXT PRIMARY KEY,
    actor_id TEXT NOT NULL REFERENCES actors(id) ON DELETE CASCADE,
    type TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    external_id TEXT,
    status TEXT NOT NULL DEFAULT 'pending',
    created_at INTEGER NOT NULL,
    delivered_at INTEGER,
    UNIQUE(actor_id, external_id)
);

CREATE INDEX IF NOT EXISTS idx_actor_inputs_actor_created ON actor_inputs(actor_id, created_at DESC, id DESC);

CREATE TABLE IF NOT EXISTS actor_messages (
    actor_id TEXT NOT NULL REFERENCES actors(id) ON DELETE CASCADE,
    seq INTEGER NOT NULL,
    role TEXT NOT NULL,
    data_json TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    PRIMARY KEY(actor_id, seq)
);

CREATE TABLE IF NOT EXISTS actor_store (
    actor_id TEXT NOT NULL REFERENCES actors(id) ON DELETE CASCADE,
    key TEXT NOT NULL,
    value_json TEXT NOT NULL,
    updated_at INTEGER NOT NULL,
    PRIMARY KEY(actor_id, key)
);

CREATE TABLE IF NOT EXISTS actor_blobs (
    actor_id TEXT NOT NULL REFERENCES actors(id) ON DELETE CASCADE,
    digest TEXT NOT NULL,
    media_type TEXT NOT NULL DEFAULT 'application/octet-stream',
    size INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY(actor_id, digest)
);
