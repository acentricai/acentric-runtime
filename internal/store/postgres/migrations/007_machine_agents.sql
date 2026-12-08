-- The agents whose actors may work on a machine ([MACH-021]): "*" for every agent, or a JSON
-- list of agent IDs. Machines from before it are for every agent, as they were.
ALTER TABLE machines ADD COLUMN IF NOT EXISTS agents_json TEXT NOT NULL DEFAULT '"*"';
