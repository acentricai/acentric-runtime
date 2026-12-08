-- What a turn keeps beyond its conversation, so that a restart takes it up where it was: where
-- it started, and how many times a restart found its call of the model owed.
CREATE TABLE IF NOT EXISTS actor_turns (
    actor_id  TEXT    PRIMARY KEY REFERENCES actors(id) ON DELETE CASCADE,
    start_seq BIGINT  NOT NULL,
    cut_offs  INTEGER NOT NULL DEFAULT 0
);

-- Entries kept, and never sent to the model again: a turn the model declined.
ALTER TABLE actor_messages ADD COLUMN left_out INTEGER NOT NULL DEFAULT 0;

-- A tool call's result, stored as it finishes, before the others of its answer.
ALTER TABLE actor_pending_calls ADD COLUMN result_json TEXT;

-- The call of its parent's that spawned a subagent: the same call made again finds it.
ALTER TABLE actors ADD COLUMN parent_call TEXT;
