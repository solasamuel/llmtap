# Changelog

Notable changes to llmtap. The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow [Semantic Versioning](https://semver.org/spec/v2.0.0.html). Until 1.0, a minor version may change behaviour.

## [Unreleased]

The first release, 0.1.0, will be cut from this section.

### Added

- `llmtap record`: a reverse proxy in front of the Anthropic or OpenAI API that stores each request and response as a golden case. Streaming responses pass through unbuffered and are reassembled for storage.
- Redaction before anything is stored: a header allowlist, detectors for API keys, tokens, private keys, emails and card numbers, and your own key and pattern rules. A case that cannot be redacted is dropped.
- A golden store in one SQLite file, with `llmtap cases`, `llmtap prompts`, `llmtap export` and `llmtap import` for a text form that diffs and merges.
- `llmtap replay`: send captured cases again with a changed system prompt (`--prompt`, `--prompt-patch`), model (`--model`) or parameters (`--param`). Includes `--dry-run`, `--max-cost`, `--sample`, rate and concurrency limits, and `--resume` for a run that stopped.
- `--judge`: a judge model compares each new answer with the captured one and gives a verdict, a score and a reason. `llmtap judge-check` measures a judge against a labelled set, and `--baseline --judge` measures its noise.
- A report after every run and `llmtap report [RUN_ID]` for a past one, with `--report-json`, `--report-junit` and `--report-md`.
- A gate for CI: exit 1 on a regression, 2 on a usage error, 3 when a run could not finish; `--fail-on`, `--min-score`, `--max-regressions`, `--max-errors`.
- `llmtap stats`: cases, tokens, cost and latency per model, and a captured-against-replayed comparison for a run.
- `llmtap mcp`: an MCP server with `replay_regression` and `cases`, and a skill for coding assistants in `skills/llmtap`.
- `make demo`: the whole loop offline, against a bundled fake provider, with no API key.
- Claude API coverage. Replay and the judge find a credential the way the SDKs do: `ANTHROPIC_API_KEY`, then `ANTHROPIC_AUTH_TOKEN`, then the `ant` CLI. `--anthropic-version` and `--anthropic-beta` replace the stored headers.
- Model-aware replay: a pre-flight check leaves out the cases a new model would reject and lists them by reason; `--adapt` rewrites the ones that have an equivalent; `--temperature-zero` is not sent where it is rejected. `models:` in `llmtap.yaml` overrides the built-in table.
- Refusals are judged without a model call, a changed stop reason is reported, and regressions in cases that use provider-run tools are listed apart.
- Claude prices with cache-read and cache-write rates, the long-prompt tier and fast mode; a warning when the built-in table is more than 90 days old.
- `record --capture-model` and `--capture-rate`, `cases --conversations`, `replay --last-turn`, for agent sessions.
- Claude traffic through Amazon Bedrock, Vertex AI, Microsoft Foundry and Claude Platform on AWS is recorded as Claude API cases; `replay --model-map` replays it against the Claude API.
- `routes:` in `llmtap.yaml`: several upstreams behind one listener, chosen by path prefix from a table fixed at start-up. Each case records its route, `replay` sends it back there with the route's credential source (`auth: none` or `auth: env:VARIABLE`), and `--route` sends every case through one route. `strip_credentials` keeps credential headers from a route's upstream. The golden store moves to schema v3.
- llama-server support in the OpenAI adapter: `timings` are parsed and stored with each case and each replayed answer (golden store schema v4, run store v5), both stream layouts for usage reassemble, and `reasoning_content` is kept as thinking that the judge never sees.
- Served-model identity for routes of `kind: llama-server`: read from `/props` and `/v1/models` off the request path, stored with each case and each run (golden store schema v5, run store v6), printed in the report; `replay --expect-served NAME|SHA256`; `llmtap served`; optional model file hash with `identity.gguf_sha256`.
- Local replay profile: `price: free`, `timeout` and `concurrency` on a route (concurrency capped by a llama-server's `total_slots`); `replay --max-duration` (`replay.max_duration`, `LLMTAP_MAX_DURATION`); a duration estimate in `--dry-run` from stored timings; `replay.order: prefix`, the default for llama-server routes, recorded with the run (run store v7).
- Prefill and decode throughput from the timings a llama-server reports: `llmtap stats` shows the median and the slowest 5% in tokens a second and the prompt-cache share for each model and served identity; `stats --run` and the run report set captured against replayed throughput with their ratio, and the JSON report gains a `throughput` object. Nothing is gated on it.
- A judge on a configured route: `--judge-model route:NAME[/MODEL]`, asked for the verdict through `response_format`, with the route's credential or none, and free on a free route. `llmtap judge RUN_ID` judges the stored answers of a run as a separate step, under the same cost cap, gate and exit codes as `replay --judge`. The largest judge prompt is checked against the judge server's context size before the first call, and `judge.budget_tokens` scales it down. `llmtap judge-check` records its result per judge identity in the run store (schema v8); a run with a route judge prints it, and `--strict-judge` requires `judge.min_agreement`.
- `egress: local-only` (or `LLMTAP_EGRESS`): llmtap connects only to loopback and private addresses and the ranges in `egress_allow`, checked on the address being dialled for the proxy, replay, the judge and the identity probe, with proxy settings from the environment ignored. A hosted route upstream, replay upstream or judge, the default Claude judge included, exits 2 before anything is sent; a refusal at dial time is a 502 during `record` and the case error `egress_refused` during replay, logged with route and host only and counted. A route marked `private: true` marks its cases `egress=local` (golden store schema v6): in every mode they are never replayed against or judged by a hosted host, and export and import keep the marker.
- Agent labels: `control_headers.agent` names a request header (such as `x-llmtap-agent`) whose value labels the agent that sent a request, and a route can give its requests an `agent`. The header is validated, removed before forwarding unless `control_headers.forward` is set, and never stored as a header; an invalid or secret-shaped value is counted and stored nowhere. The label is stored with the case (golden store schema v7) and is part of the request hash only when set. `--filter agent=NAME` on `cases`, `prompts`, `stats`, `export` and `replay` (these commands now all take `--filter`), and `llmtap agents` lists each agent's cases, models and prompt fingerprints.
- Per-agent results: conversation grouping and `--last-turn` never join cases of different agents or routes; `llmtap stats --by agent`; a run over several agents reports its verdict counts per agent in the text and Markdown reports and as `agents` in the JSON report (each case also carries its `agent`); the MCP tools `cases` and `replay_regression` take an `agent` argument.
- `docs/pi.md`: recording Pi through llmtap by configuration alone, with each hat labelled; wire fixtures of Pi's request shapes for Chat Completions and Messages (hand-written, to be replaced by recordings).
- `docs/local-regression.md`: a regression suite for a private assistant on a local model, from a week of capture to a gated model swap and a gated prompt change for one agent; `make demo-local` runs the walk-through offline.

### Fixed

- Streamed Chat Completions replies keep top-level fields from every chunk, the last value winning. Fields a server sends on the closing chunk, such as llama-server's `timings`, were lost.
- A response with no usage is stored with unknown token counts, not zeros, and is never priced at $0. `cases`, `cases show` and `stats` print `unknown`; JSON gives null. The golden store moves to schema v2 and the run store to v4: a store is upgraded the first time a command that writes to it, such as `llmtap record` or `llmtap import`, opens it.
- `cases show` prints the stored request headers.
- `cases show` prices a case at today's prices, as `stats` does.

### Known limitations

- `llmtap scan` (re-check a store against new redaction rules) is not implemented.
- Redaction is pattern-based and does not find personal data written as free text. See [SECURITY.md](SECURITY.md).
- Tools are not executed again during replay: a case with tool results replays the results that were captured.
- Prices are built in for current Claude models only; add others under `pricing:` in `llmtap.yaml`.
