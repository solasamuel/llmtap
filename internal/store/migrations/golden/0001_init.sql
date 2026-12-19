-- Golden store, schema v1.
--
-- One row per captured case. Every JSON column holds redacted data: the
-- only writer is Golden.SaveCases, which takes redact.Redacted.
CREATE TABLE cases (
  id                 INTEGER PRIMARY KEY,
  request_hash       TEXT    NOT NULL,           -- sha256 of provider, endpoint and the redacted request
  copy               INTEGER NOT NULL DEFAULT 0, -- 0 unless stored with deduplication off
  captured_at        TEXT    NOT NULL,           -- RFC 3339, UTC
  provider           TEXT    NOT NULL,
  endpoint           TEXT    NOT NULL,
  model              TEXT    NOT NULL,
  prompt_fp          TEXT    NOT NULL,           -- fingerprint of the system prompt, or 'none'
  stream             INTEGER NOT NULL,
  headers            TEXT    NOT NULL,           -- JSON object
  params             TEXT    NOT NULL,           -- JSON object
  request            TEXT    NOT NULL,           -- JSON, as the provider received it
  canonical          TEXT    NOT NULL,           -- JSON, provider-neutral view of the request
  response           TEXT    NOT NULL,           -- JSON, non-streaming shape
  output             TEXT    NOT NULL,           -- JSON, provider-neutral view of the response
  latency_ms         INTEGER NOT NULL,
  ttfb_ms            INTEGER NOT NULL,
  input_tokens       INTEGER NOT NULL,
  output_tokens      INTEGER NOT NULL,
  cache_read_tokens  INTEGER NOT NULL,
  cache_write_tokens INTEGER NOT NULL,
  cost_usd           REAL,                       -- NULL: the model's price is unknown
  hit_count          INTEGER NOT NULL DEFAULT 1,
  tags               TEXT    NOT NULL DEFAULT '[]', -- JSON array of strings
  UNIQUE (request_hash, copy)
);
CREATE INDEX cases_prompt_fp   ON cases(prompt_fp);
CREATE INDEX cases_model       ON cases(model);
CREATE INDEX cases_captured_at ON cases(captured_at);

CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL) WITHOUT ROWID;
INSERT INTO meta(key, value) VALUES ('kind', 'golden');
