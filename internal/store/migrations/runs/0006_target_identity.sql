-- Run store, schema v6.
--
-- The served identity of a run's replay target, read before the first
-- request, as JSON; NULL when the target is not a llama-server route.
-- changed_identity is what the server was found to be serving instead,
-- when that changed while the run was under way.
ALTER TABLE runs ADD COLUMN target_identity TEXT;
ALTER TABLE runs ADD COLUMN changed_identity TEXT;
