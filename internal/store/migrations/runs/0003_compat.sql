-- Run store, schema v3: model-aware replay.
--
-- compat is what the pre-flight check decided for a run: whether requests
-- are adapted to the model, the cases it skipped as incompatible and why,
-- and notes for the report. adapted is what was rewritten in one case's
-- request before it was sent.
ALTER TABLE runs ADD COLUMN compat TEXT NOT NULL DEFAULT '{}';       -- JSON object
ALTER TABLE results ADD COLUMN adapted TEXT NOT NULL DEFAULT '[]';  -- JSON array of strings
