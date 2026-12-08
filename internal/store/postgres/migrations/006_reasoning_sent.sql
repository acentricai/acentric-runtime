-- The reasoning level an actor's calls go on being sent with, after its level was changed by a
-- message in its conversation: empty when its calls are sent with its own.
ALTER TABLE actor_reasoning ADD COLUMN IF NOT EXISTS reasoning_sent TEXT NOT NULL DEFAULT '';
