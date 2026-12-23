-- Golden store, schema v4.
--
-- The prefill and decode figures a server reported for the response, as
-- JSON. NULL when it reported none, which is not the same as zeros.
ALTER TABLE cases ADD COLUMN timings TEXT;
