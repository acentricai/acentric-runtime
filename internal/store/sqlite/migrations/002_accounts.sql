CREATE TABLE IF NOT EXISTS accounts (
    id TEXT PRIMARY KEY,
    provider TEXT NOT NULL,
    name TEXT NOT NULL UNIQUE,
    credential TEXT NOT NULL,
    sealed_credential BLOB NOT NULL,
    base_url TEXT,
    signin_email TEXT,
    signin_signed_out TEXT NOT NULL DEFAULT '',
    is_default INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_accounts_provider_created ON accounts(provider, created_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_accounts_created_id ON accounts(created_at DESC, id DESC);
