-- Golden store, schema v2.
--
-- Token counts may be NULL: the response carried no usage, so the counts
-- are unknown, which is not the same as zero. SQLite cannot drop NOT NULL
-- from a column, so the table is rebuilt. Every row keeps what it holds;
-- rows written by v1 keep their counts, zeros included.
CREATE TABLE cases_v2 (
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
  input_tokens       INTEGER,                    -- the four counts are NULL together:
  output_tokens      INTEGER,                    -- the response carried no usage
  cache_read_tokens  INTEGER,
  cache_write_tokens INTEGER,
  cost_usd           REAL,                       -- NULL: unknown
  hit_count          INTEGER NOT NULL DEFAULT 1,
  tags               TEXT    NOT NULL DEFAULT '[]', -- JSON array of strings
  UNIQUE (request_hash, copy)
);
INSERT INTO cases_v2 (id, request_hash, copy, captured_at, provider, endpoint, model, prompt_fp, stream, headers, params,
  request, canonical, response, output, latency_ms, ttfb_ms, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens,
  cost_usd, hit_count, tags)
SELECT id, request_hash, copy, captured_at, provider, endpoint, model, prompt_fp, stream, headers, params,
  request, canonical, response, output, latency_ms, ttfb_ms, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens,
  cost_usd, hit_count, tags
FROM cases;
DROP TABLE cases;
ALTER TABLE cases_v2 RENAME TO cases;
CREATE INDEX cases_prompt_fp   ON cases(prompt_fp);
CREATE INDEX cases_model       ON cases(model);
CREATE INDEX cases_captured_at ON cases(captured_at);
