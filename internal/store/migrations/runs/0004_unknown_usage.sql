-- Run store, schema v4.
--
-- A replayed answer may carry no usage. Its token columns then hold 0 and
-- this flag says they are unknown, not zero.
ALTER TABLE results ADD COLUMN usage_unknown INTEGER NOT NULL DEFAULT 0;
