-- Run store, schema v5.
--
-- The prefill and decode figures a server reported for a replayed answer,
-- as JSON. NULL when it reported none.
ALTER TABLE results ADD COLUMN timings TEXT;
