-- Run store, schema v2: the separate judge votes behind a verdict.
--
-- With more than one vote asked for, the verdict's outcome is the
-- majority; the votes are kept so that a split can be shown.
ALTER TABLE verdicts ADD COLUMN votes TEXT NOT NULL DEFAULT '[]'; -- JSON array of outcomes
