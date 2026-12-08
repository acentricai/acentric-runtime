-- What an input's handler made of what was sent, when it was sent: what the actor reads of it.
ALTER TABLE actor_inputs ADD COLUMN IF NOT EXISTS content_json TEXT;
