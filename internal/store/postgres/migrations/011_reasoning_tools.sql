-- The tools an actor's calls go on being sent with, where its model takes a change of tools in
-- its conversation: a JSON list, empty when its calls are sent with its own.
ALTER TABLE actor_reasoning ADD COLUMN IF NOT EXISTS reasoning_tools TEXT NOT NULL DEFAULT '';
