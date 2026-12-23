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
| `wire/pi_stream_usage` | A request from Pi's `openai-completions` API: streamed, with `stream_options.include_usage`, offering the read, bash, edit and write tools; the reply is a call of `read` |
| `wire/pi_stream_no_usage` | The next turn of the same session from a provider configured with `compat.supportsUsageInStreaming: false`: no `stream_options`, a tool result in the conversation, and a reply without `usage` |

The two Pi fixtures were written from Pi's source and documentation as read in December 2026 (the request builder of its Chat Completions API and the schemas of its four built-in tools; tool descriptions are shortened). They are not recordings of a Pi session: replace them with recordings, and take them off this list.
