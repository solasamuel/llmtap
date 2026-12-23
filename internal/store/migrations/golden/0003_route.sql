-- Golden store, schema v3.
--
-- Each case records the route it came through. A case captured before
-- routes existed, or without a route table, is on the route 'default'.
ALTER TABLE cases ADD COLUMN route TEXT NOT NULL DEFAULT 'default';
