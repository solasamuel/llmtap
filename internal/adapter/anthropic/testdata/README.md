# Fixtures in this directory

`wire/` holds request and response pairs with the canonical form each normalises to; `stream/` holds event streams with the response each reassembles to.

## Hand-written fixtures, to be replaced by recordings

These were written by hand from Pi's source and documentation as read in December 2026 (the request builder of its `anthropic-messages` API and the schemas of its four built-in tools; tool descriptions are shortened). They are not recordings of a Pi session. Replace each with a recording, regenerate its golden file with `go test ./internal/adapter/anthropic -update`, and take it off this list.

| Fixture | What it stands for |
|---|---|
| `wire/pi_stream_tools` | A first turn from Pi: streamed, the system prompt as a text block with `cache_control`, the read, bash, edit and write tools; the reply is a call of `bash` |
| `wire/pi_tool_result_turn` | The next turn of the same session, carrying the tool result |
