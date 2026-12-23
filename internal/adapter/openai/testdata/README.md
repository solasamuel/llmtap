# Fixtures in this directory

`wire/` holds request and response pairs with the canonical form each normalises to; `stream/` holds event streams with the response each reassembles to.

## Hand-written fixtures, to be replaced by recordings

These were written by hand from the documented shapes of llama-server (its README and source as read in December 2026, and one stream observed on build b13556). They are not recordings. Replace each with a recording from the build in use, regenerate its golden file with `go test ./internal/adapter/openai -update`, and take it off this list.

| Fixture | What it stands for |
|---|---|
| `stream/llama_server_finish_chunk` | A stream with `usage` and `timings` on the chunk that carries `finish_reason` |
| `stream/llama_server_usage_chunk` | A stream with `usage` and `timings` on a separate final chunk with empty `choices` (`stream_options.include_usage`) |
| `stream/llama_server_reasoning` | A streamed reply with `reasoning_content` deltas |
| `wire/llama_server_text` | A non-streaming reply with `timings` and `system_fingerprint` |
| `wire/llama_server_stream` | A streamed request, with the reply both stream layouts reassemble to |
| `wire/llama_server_reasoning` | A reply with `reasoning_content` |
| `wire/llama_server_jinja_tool_call` | A tool call under `--jinja`, assumed to have the standard Chat Completions `tool_calls` shape |
