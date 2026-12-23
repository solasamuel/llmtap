-- Golden store, schema v5.
--
-- Which model a local server was serving when a case was captured. One
-- identity is one row; a case points at it, or holds NULL when it is not
-- known. Only the base name of the model file is kept, never its
-- directory.
CREATE TABLE served_models (
  id INTEGER PRIMARY KEY,
  served_name TEXT NOT NULL,
  file_base TEXT NOT NULL,
  file_size INTEGER,
  n_params INTEGER,
  build TEXT NOT NULL,
  chat_template_sha256 TEXT NOT NULL,
  gguf_sha256 TEXT NOT NULL DEFAULT '',
  UNIQUE (served_name, file_base, file_size, build, chat_template_sha256, gguf_sha256)
);

ALTER TABLE cases ADD COLUMN served_model INTEGER REFERENCES served_models(id);
