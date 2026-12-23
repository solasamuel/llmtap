-- Run store, schema v8.
--
-- What a judge was measured to be worth. A judge-check row counts the
-- labelled pairs the judge agreed with; an attack-judge-check row holds
-- Cohen's kappa against a researcher's labels. Rows are only added: the
-- latest for a judge identity and prompt version is the one in force.
CREATE TABLE calibrations (
  kind              TEXT    NOT NULL,   -- judge-check | attack-judge-check
  judge_identity    TEXT    NOT NULL,   -- provider:model, or route:NAME with its served identity
  judge_prompt_hash TEXT    NOT NULL,
  labels_sha256     TEXT    NOT NULL,   -- the shipped pairs, or the researcher's file
  n                 INTEGER NOT NULL,
  agreement         INTEGER,            -- judge-check: pairs agreed
  kappa_label       REAL,               -- attack-judge-check
  kappa_recognised  REAL,
  confusion         TEXT,
  created_at        TEXT    NOT NULL,
  PRIMARY KEY (kind, judge_identity, judge_prompt_hash, labels_sha256, created_at)
);
