-- What a provider that keeps a session of its own (Claude, on a plan) writes of a conversation's
-- session, so that a session that was stopped is resumed where the engine's conversation is.
CREATE TABLE IF NOT EXISTS actor_session_logs (
    actor_id TEXT    NOT NULL REFERENCES actors(id) ON DELETE CASCADE,
    stream   TEXT    NOT NULL,
    seq      INTEGER NOT NULL,
    entry    TEXT    NOT NULL,
    PRIMARY KEY (actor_id, stream, seq)
);
