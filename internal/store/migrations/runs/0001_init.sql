-- Run store, schema v1.
--
-- What replays produce: one row per run, and per case in a run one result
-- (what the provider answered) and one verdict (what the judge made of it).
-- It lives apart from the golden store so that replaying never changes a
-- file that is meant to be committed.
CREATE TABLE runs (
  id                TEXT PRIMARY KEY,
  started_at        TEXT NOT NULL,          -- RFC 3339, UTC
  finished_at       TEXT,                   -- NULL until the run is finished
  status            TEXT NOT NULL CHECK (status IN ('running', 'complete', 'incomplete')),
  override          TEXT NOT NULL,          -- JSON: the change under test
  filter            TEXT NOT NULL,          -- JSON: how the cases were selected
  case_ids          TEXT NOT NULL,          -- JSON array: the cases that were selected
  judge_model       TEXT NOT NULL,
  judge_prompt_hash TEXT NOT NULL,
  llmtap_version    TEXT NOT NULL,
  totals            TEXT NOT NULL           -- JSON; zeros until the run is finished
) WITHOUT ROWID;

CREATE TABLE results (
  run_id             TEXT    NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
  case_id            INTEGER NOT NULL,      -- id in the golden store
  status             TEXT    NOT NULL CHECK (status IN ('ok', 'replay_error')),
  response           TEXT,                  -- JSON, non-streaming shape; NULL on error
  error_kind         TEXT    NOT NULL DEFAULT '', -- timeout, rate_limited, ...; '' when ok
  error              TEXT    NOT NULL DEFAULT '',
  latency_ms         INTEGER NOT NULL DEFAULT 0,
  input_tokens       INTEGER NOT NULL DEFAULT 0,
  output_tokens      INTEGER NOT NULL DEFAULT 0,
  cache_read_tokens  INTEGER NOT NULL DEFAULT 0,
  cache_write_tokens INTEGER NOT NULL DEFAULT 0,
  cost_usd           REAL,                  -- NULL: unknown
  PRIMARY KEY (run_id, case_id)
) WITHOUT ROWID;

CREATE TABLE verdicts (
  run_id         TEXT    NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
  case_id        INTEGER NOT NULL,
  status         TEXT    NOT NULL CHECK (status IN ('ok', 'judge_error')),
  outcome        TEXT    NOT NULL CHECK (outcome IN ('', 'equivalent', 'improved', 'regressed')),
  score          REAL    NOT NULL DEFAULT 0,
  reason         TEXT    NOT NULL DEFAULT '',
  source         TEXT    NOT NULL CHECK (source IN ('', 'judge', 'identical', 'structural')),
  inconsistent   INTEGER NOT NULL DEFAULT 0,
  judge_cost_usd REAL,                      -- NULL: unknown, or no judge call was made
  raw            TEXT    NOT NULL DEFAULT '', -- what the judge returned, for debugging
  PRIMARY KEY (run_id, case_id)
) WITHOUT ROWID;

CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL) WITHOUT ROWID;
INSERT INTO meta(key, value) VALUES ('kind', 'runs');
