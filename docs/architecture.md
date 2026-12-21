# llmtap — Software Architecture

Version 1.0 · 18 December 2026 · Based on llmtap Spec v1.0 (November 2026)

Companion documents: [product-backlog.json](product-backlog.json) (epics, features, tasks) and [test-plan.json](test-plan.json) (test cases linked to features and acceptance criteria). Feature ids such as `F2.2` refer to the backlog.

---

## 1. What llmtap is

llmtap is a single Go binary with two jobs:

1. **Record.** A local reverse proxy sits between an application and its LLM provider and stores each successful request/response pair as a redacted *golden case*.
2. **Replay.** The stored requests are re-issued with one thing changed (system prompt, model or parameters). An LLM judge compares each new output with the original and returns `equivalent`, `improved` or `regressed`. Any regression makes the process exit non-zero.

The product is the second job. Capture exists to feed it.

### Scope of v1

| In | Out |
|---|---|
| Anthropic Messages API (`POST /v1/messages`) | OpenAI Responses API, embeddings, images, audio, batch |
| OpenAI Chat Completions (`POST /v1/chat/completions`) and compatible servers | TLS interception / forward-proxy mode (llmtap is a base-URL reverse proxy only) |
| Streaming (SSE) and non-streaming capture | Multi-user or hosted deployment |
| Prompt, model and parameter overrides | Re-executing tools during replay (see §9.4) |
| MCP stdio server with two tools | A web UI |

---

## 2. Changes to the spec, and why

The design review found places where spec v1.0, built literally, would break on real traffic or leak data. Each change below is reflected in the backlog.

| # | Spec v1.0 | This architecture | Reason |
|---|---|---|---|
| 1 | `ModifyResponse` calls `io.ReadAll` on the body, then restores it | The body is wrapped in a tee that copies bytes as the client reads them (§6) | `ReadAll` holds the whole response before the client sees a byte. For SSE that turns a token stream into one delayed blob, which contradicts "tee, never gate". |
| 2 | Streaming not mentioned | SSE streams are reassembled into the equivalent non-streaming response before storage (§6.4) | Most production LLM traffic streams. A case must hold a final message, not a pile of deltas. |
| 3 | "The Authorization header is dropped" | Stored headers are an allowlist; credential headers are hard-denied (§8) | Anthropic keys travel in `x-api-key`, not `Authorization`. A denylist misses the next header too. |
| 4 | Redaction is a step before `Save` | `store.SaveCase` only accepts a `redact.Redacted` value (§8.3) | An ordering convention gets broken by the next refactor. A type makes the unredacted path a compile error. |
| 5 | `--prompt v2.md` replaces "the prompt" | Cases carry a prompt fingerprint; replay refuses to apply one prompt file to cases with different system prompts (§9.2) | A real store holds traffic from several prompts. Overwriting all of them with one file produces hundreds of false regressions. |
| 6 | Whole-prompt replacement only | `--prompt-patch 'old=>new'` edits inside the captured system prompt | System prompts often contain per-request interpolated text. Replacing the whole prompt throws that away. |
| 7 | One SQLite store | Golden store (committable) and run store (`.llmtap/runs.db`, ignored) are separate files (§5) | Every replay would otherwise rewrite a binary file that is meant to be a stable fixture. |
| 8 | Store is "safe to commit" | Adds deterministic JSONL export/import (`F5.4`) and keeps the placeholder salt outside the store | A SQLite file does not diff or merge. A salt committed next to hashed placeholders lets low-entropy values be brute-forced. |
| 9 | Replay cost not addressed | `--dry-run`, `--max-cost`, `--sample`, per-call caps for MCP (§9.5) | Replaying 214 cases plus 214 judge calls spends money. An agent calling the tool in a loop spends more. |
| 10 | Judge returns JSON | Judge output is validated as untrusted input; failures are `judge_error`, never a pass (§10) | A judge that returns prose, or is steered by text inside the output it is grading, must not turn the gate green. |
| 11 | Exit non-zero on regression | Four exit codes separate "regressed" from "could not tell" (§11) | CI needs to distinguish a real regression from a provider outage. |
| 12 | Every response is saved | Only complete 2xx responses on generation endpoints become cases (§6.5) | A 429, a truncated stream or a `count_tokens` call is not a golden answer. |
| 13 | `Director` | `Rewrite` | `Director` is the legacy hook and mishandles hop-by-hop headers; `Rewrite` with `SetURL` is the supported form. |
| 14 | SQLite via modernc or mattn | modernc.org/sqlite | mattn needs cgo, which breaks `go install` on machines without a C toolchain and complicates cross-compilation. |

**Effect on the estimate.** The spec's 3–4 evenings describes a thinner build. The P0 backlog totals 128.5 hours, including the Claude API work added in §20. Items 1–4 and 12 are not optional: without them the proxy breaks streaming apps or stores secrets. If time is the constraint, cut P1/P2 features and the OpenAI adapter before cutting those.

---

## 3. Quality attributes

| Attribute | Target | Mechanism | Verified by |
|---|---|---|---|
| Transparency | Response bytes identical to upstream | Tee, no body mutation | `F2.1` |
| Latency | ≤ 1 ms p50 and ≤ 5 ms p99 added; ≤ 1 ms added time to first byte | Streaming tee, capture off the request path | `F2.2`, `F10.3` |
| Capture isolation | Capture failure never reaches the client | Bounded queue, drop on full, `recover` | `F2.3` |
| Confidentiality | No credential or configured pattern on disk or in logs | Allowlist, typed redaction, canary tests | `F4.*`, `F1.3` |
| Cost safety | Spend never exceeds the stated cap | Dry run, budget check before each dispatch | `F6.4`, `F9.2` |
| Verdict integrity | A failed judgement is never a pass | Strict parsing, error state, exit code 3 | `F7.2`, `F8.3` |
| Portability | One static binary, six OS/arch targets | Pure Go, no cgo | `F1.4`, `F10.2` |

---

## 4. System overview

```mermaid
flowchart LR
  app[Application] -->|HTTP, base URL = localhost:7070| proxy
  subgraph llmtap record
    proxy[Reverse proxy + tee] -->|completed exchange| queue[(Bounded queue)]
    queue --> worker[Capture worker:<br/>decode → reassemble → normalise → redact → hash]
  end
  proxy <-->|unchanged bytes| upstream[LLM provider]
  worker --> golden[(Golden store<br/>cases.db)]

  subgraph llmtap replay
    select[Select cases + Override] --> exec[Replay executor]
    exec --> judge[Judge]
    judge --> gate[Report + gate]
  end
  golden -->|read-only| select
  exec <--> upstream
  judge <--> judgeprov[Judge model]
  exec --> runs[(Run store<br/>.llmtap/runs.db)]
  judge --> runs
  gate --> out[stdout report, JSON/JUnit/MD, exit code]

  agent[Coding agent] -->|MCP stdio| mcp[llmtap mcp]
  mcp --> select
  mcp --> golden
```

### 4.1 Package layout

```
main.go                 entry point; maps error kinds to exit codes
internal/
  cli/                  cobra commands; flag parsing only, no logic
  config/               Config struct, layered loading, validation
  model/                canonical types: Case, Conversation, Message, Block, Output, Usage, Override
  jsonx/                raw-JSON helpers shared by the adapters; numbers keep their exact text
  proxy/                reverse proxy, teeBody, eligibility
  capture/              bounded queue, workers, counters
  sse/                  SSE parser
  adapter/              Adapter interface and registry
    anthropic/          normalise, stream accumulator, BuildRequest, ParseResponse
    openai/             same for Chat Completions
    wiretest/           wire-fixture harness: load, golden compare, -update
  redact/               rules, detectors, Redacted type
  store/                golden store and run store (SQLite), migrations, filters
  provider/             outbound HTTP client for replay and judge (auth, retry)
  replay/               selection, executor, budget, resume
  statedir/             the state directory: created private, with its own .gitignore
  judge/                prompt, client, verdict parser, pre-checks
  gate/                 pure gate policy: results → exit decision
  report/               one model of a run; text, JSON, JUnit, Markdown renderers
  stats/                percentiles and per-model summaries
  pricing/              embedded price table, cost calculation
  mcpserver/            MCP tools
  fakellm/              scriptable fake provider for tests and the demo
skills/llmtap/SKILL.md
```

Dependency rule: `cli` and `mcpserver` depend on everything; `model` depends on nothing; `store` depends on `model`, `redact`, `jsonx` and `exit` only; `adapter/*` never imports `store`. `replay`, `judge` and `report` use only canonical types and never branch on provider.

Third-party dependencies are kept to four: `spf13/cobra`, `modernc.org/sqlite`, `gopkg.in/yaml.v3` and the official MCP Go SDK. HTTP, JSON, logging (`log/slog`) and rate limiting come from the standard library and `golang.org/x/time`.

---

## 5. Data model

### 5.1 Core types

```go
// model.Case — one golden request/response pair, already redacted when stored.
type Case struct {
    ID          int64
    CapturedAt  time.Time
    Provider    string          // "anthropic" | "openai"
    Endpoint    string          // "/v1/messages"
    Headers     map[string][]string // allowlisted request headers a replay sends again; never a credential
    Model       string
    Params      map[string]json.RawMessage // every request field that is not the conversation; raw, so 0.10 stays 0.10
    Request     json.RawMessage // raw provider request, redacted; used for same-provider replay
    Canonical   Conversation    // provider-neutral view: system, messages, tools, tool choice, provider-only features
    Response    json.RawMessage // non-streaming-shaped provider response, redacted
    Output      Output          // provider-neutral: blocks, canonical stop reason, provider's own stop reason
    Stream      bool            // captured as SSE
    PromptFP    string          // fingerprint of the system prompt
    RequestHash string          // sha256 of provider, endpoint and the redacted request in canonical form
    LatencyMs   int64
    TTFBMs      int64
    Usage       Usage           // input, output, cache read, cache write tokens; the four never overlap
    CostUSD     *float64        // nil = unknown model price
    HitCount    int
    Copy        int             // tells apart cases with one request stored with deduplication off
    Tags        []string
}

type Override struct {
    Prompt      *string           // replace system prompt
    PromptPatch []Patch           // find → replace inside system prompt
    Model       *string
    Params      map[string]any    // nil value deletes the key
}

type Verdict struct {
    CaseID  int64
    Outcome string   // equivalent | improved | regressed
    Score   float64  // 0..1; see §10.2
    Reason  string
}
```

The spec's `Case` kept one `Request` field. Two are kept here: the raw redacted request gives lossless replay against the same provider (unknown fields survive), and the canonical view serves the judge, the report, filters and cross-provider replay.

### 5.2 Golden store (`cases.db`)

```sql
CREATE TABLE cases (
  id                 INTEGER PRIMARY KEY,
  request_hash       TEXT    NOT NULL,           -- sha256 of provider, endpoint and the redacted request
  copy               INTEGER NOT NULL DEFAULT 0, -- 0 unless stored with deduplication off
  captured_at        TEXT    NOT NULL,           -- RFC 3339, UTC, fixed width
  provider           TEXT    NOT NULL,
  endpoint           TEXT    NOT NULL,
  model              TEXT    NOT NULL,
  prompt_fp          TEXT    NOT NULL,           -- or 'none'
  stream             INTEGER NOT NULL,
  headers            TEXT    NOT NULL,           -- JSON
  params             TEXT    NOT NULL,           -- JSON
  request            TEXT    NOT NULL,           -- JSON, as the provider received it
  canonical          TEXT    NOT NULL,           -- JSON
  response           TEXT    NOT NULL,           -- JSON
  output             TEXT    NOT NULL,           -- JSON
  latency_ms         INTEGER NOT NULL,
  ttfb_ms            INTEGER NOT NULL,
  input_tokens       INTEGER NOT NULL, output_tokens      INTEGER NOT NULL,
  cache_read_tokens  INTEGER NOT NULL, cache_write_tokens INTEGER NOT NULL,
  cost_usd           REAL,                       -- NULL = unknown
  hit_count          INTEGER NOT NULL DEFAULT 1,
  tags               TEXT    NOT NULL DEFAULT '[]', -- JSON array
  UNIQUE (request_hash, copy)
);
CREATE INDEX cases_prompt_fp   ON cases(prompt_fp);
CREATE INDEX cases_model       ON cases(model);
CREATE INDEX cases_captured_at ON cases(captured_at);
CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL) WITHOUT ROWID;
```

**Opening.** `store.OpenGolden(ctx, path, mode)`. The driver is `modernc.org/sqlite`, pure Go.

- *Read-write* creates the store if it is missing and upgrades an older schema. It has one writer connection (`busy_timeout=5000`, `journal_mode=WAL`, `synchronous=NORMAL`, `foreign_keys=ON`, transactions begin `IMMEDIATE`) and a pool of four connections that can only read (`query_only`).
- *Read-only* is what every command that only reads uses: `cases`, `prompts`, `export`, and later `replay`. It refuses a missing store, runs no migration, and changes nothing, including files beside the store.
- Before anything else the file is inspected through a read-only connection. A file that is not a SQLite database, that belongs to something else (each kind of llmtap store has its own SQLite `application_id`), or that has a newer schema than the binary knows, is refused with exit 2 and is not modified.

**One file at rest.** A store is in write-ahead-log mode only while it is open for writing. On close the log is folded into the main file and the journal mode is set back to `DELETE`, so what is left is `cases.db` alone. That is what makes read-only access leave no trace: a database left in WAL mode needs a `-shm` file even to be read. The cost is that a `record` session that captures nothing still changes a few header bytes of the file.

`synchronous=NORMAL` means a power cut can lose the last few commits. It cannot corrupt the store, and a killed process loses nothing that was committed.

**Migrations** are SQL files embedded in the binary, one per schema version, kept in `PRAGMA user_version`. Each runs in a transaction together with its version bump, so it happens completely or not at all.

**Saving.** `SaveCases(ctx, []redact.Redacted, SaveOptions)` writes a batch in one transaction, all or nothing; `SaveCase` is a batch of one. It is one of two ways in, and both take `redact.Redacted` (§8.3). The prompt fingerprint is derived at this point from the redacted system prompt, so it always agrees with what is stored.

**Deduplication.** `request_hash` is computed after redaction, so it cannot act as an oracle for a secret. A request already in the store is not stored again: `hit_count` goes up and the first response and its capture time are kept. `record` reports such an exchange as deduplicated, not captured.

With `--no-dedup` every exchange is stored. The copies keep the true request hash and get a `copy` number: 0, 1, 2, and so on. (An earlier draft salted the hash with the capture time. That would have made the hash useless for finding copies of one request, and for importing idempotently.)

**Prompt fingerprint.** The first 12 hex characters of the SHA-256 of the system prompt with each run of whitespace collapsed to a space; `none` for a request without one. The same text has the same fingerprint on every provider.

**Filters.** `store.Filter` selects by provider, model, prompt fingerprint, time range, ids, tag and text, with limit and offset. It compiles to a `WHERE` clause in which every value is a bound parameter; lists of ids travel as one JSON parameter. The text filter looks in what was said (system prompt, messages, tool inputs and results, output), ignores ASCII letter case, and does not match JSON structure, field names or tool names.

**Tags** label the cases of a `record` session (`--tag a,b`, or `capture.tags`). A tag is at most 64 bytes with no spaces or commas. Tags pass through redaction like any other text.

**Throughput.** About 24,000 cases a second in batches of 100, and about 7,700 a second one at a time, for 2 KB cases on the development machine. `record` saves one at a time: the capture path never comes near that rate, and a case is then on disk as soon as it is counted.

#### Commands over the store

| Command | Output |
|---|---|
| `llmtap cases [filters]` | A table, 50 cases unless `--limit` says otherwise. `--json` prints `{"total", "offset", "cases": [...]}` where each case has `id`, `captured_at`, `provider`, `endpoint`, `model`, `prompt_fp`, `request_hash`, `copy`, `stream`, `hit_count`, `tags`, `latency_ms`, `ttfb_ms`, `usage`, `cost_usd` (null when unknown), `input_preview` and `output_preview` (200 characters each). `total` counts every match, not just the page. |
| `llmtap cases show ID` | The case's metadata, then its request and response as indented JSON. `--json` prints the whole case. |
| `llmtap prompts` | One row per fingerprint: case count, models, first 80 characters. `--json` prints `{"prompts": [...]}`. |
| `llmtap export [-o FILE]` | One line of JSON per case, sorted by request hash and copy, without row ids. The same cases always give the same bytes. |
| `llmtap import FILE` | Reads an export into a store, redacting every line again. Idempotent; all or nothing. |

The fixture workflow is described in [fixtures.md](fixtures.md).

### 5.3 Run store (`.llmtap/runs.db`)

```sql
CREATE TABLE runs (
  id TEXT PRIMARY KEY,           -- start time to the second, then six random hex characters
  started_at TEXT NOT NULL, finished_at TEXT,
  status TEXT NOT NULL,          -- running | complete | incomplete
  override TEXT NOT NULL, filter TEXT NOT NULL,   -- JSON
  judge_model TEXT NOT NULL, judge_prompt_hash TEXT NOT NULL,
  llmtap_version TEXT NOT NULL, totals TEXT NOT NULL
);
CREATE TABLE results (
  run_id TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE, case_id INTEGER NOT NULL,
  status TEXT NOT NULL,          -- ok | replay_error
  response TEXT, error TEXT NOT NULL, latency_ms INTEGER NOT NULL,
  input_tokens INTEGER NOT NULL, output_tokens INTEGER NOT NULL,
  cache_read_tokens INTEGER NOT NULL, cache_write_tokens INTEGER NOT NULL, cost_usd REAL,
  PRIMARY KEY (run_id, case_id)
);
CREATE TABLE verdicts (
  run_id TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE, case_id INTEGER NOT NULL,
  status TEXT NOT NULL,          -- ok | judge_error
  outcome TEXT NOT NULL, score REAL NOT NULL, reason TEXT NOT NULL,
  source TEXT NOT NULL,          -- judge | identical | structural
  inconsistent INTEGER NOT NULL, judge_cost_usd REAL, raw TEXT NOT NULL,
  votes TEXT NOT NULL,           -- JSON array of outcomes; added in schema v2
  PRIMARY KEY (run_id, case_id)
);
```

`store.OpenRuns` opens it the same way as the golden store, with its own migrations and application id; neither kind of store opens as the other.

- `CreateRun` records the override, the filter, the judge model, the judge prompt hash and the llmtap version, with status `running`.
- `SaveResult` and `SaveVerdict` commit before they return, so a crash or a kill loses at most the replays still in flight. Saving a case's result again within a run replaces it.
- `FinishRun` sets `complete` or `incomplete` and the totals. A run still marked `running` long after it started was interrupted.

During replay the golden store is opened read-only. `.llmtap/` is created with its own `.gitignore` and also holds the placeholder salt. Replay output is not redacted: the run store is local working state and is never committed.

---

## 6. Record path

### 6.1 Sequence

```mermaid
sequenceDiagram
  participant A as App
  participant P as Proxy
  participant U as Upstream
  participant Q as Queue
  participant W as Worker
  participant S as Golden store
  A->>P: POST /v1/messages (stream)
  Note over P: wrap request body in tee
  P->>U: same request, upstream host
  U-->>P: 200 text/event-stream
  Note over P: wrap response body in tee
  loop each chunk
    U-->>P: chunk
    P-->>A: chunk (flushed immediately)
  end
  Note over P: body EOF → exchange complete
  P-)Q: try-enqueue (never blocks)
  Q-)W: exchange
  W->>W: decode → reassemble → normalise → redact → hash
  W->>S: SaveCase(Redacted)
```

### 6.2 Proxy

```go
func (t *Tap) Handler() http.Handler {
    rp := &httputil.ReverseProxy{
        Rewrite: func(pr *httputil.ProxyRequest) {
            pr.SetURL(t.upstream)            // fixed at startup; also sets Host
            narrowAcceptEncoding(pr.Out)     // offer ∩ {gzip, identity}
        },
        FlushInterval: -1,                   // flush every write; SSE must not batch
        ModifyResponse: func(resp *http.Response) error {
            ex := exchangeFrom(resp.Request.Context())
            if ex == nil || !eligible(resp) { // counted skip
                return nil
            }
            ex.begin(resp)
            resp.Body = newTeeBody(resp.Body, t.cfg.MaxCaptureBytes, func(b []byte, complete bool) {
                ex.finish(b, complete)
                t.pipeline.TryEnqueue(ex)    // non-blocking; drops when full
            })
            return nil
        },
        ErrorHandler: t.badGateway,
    }
    return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        if ex := t.newExchange(r); ex != nil {
            r.Body = newTeeBody(r.Body, t.cfg.MaxCaptureBytes, ex.setRequestBody)
            r = r.WithContext(withExchange(r.Context(), ex))
        }
        rp.ServeHTTP(w, r)
    })
}
```

Points that matter:

- **`teeBody`** is an `io.ReadCloser` that forwards `Read` to the underlying body and appends what was read to a capped buffer. On `io.EOF` it reports `complete=true`; on `Close` before EOF (client went away) it reports `complete=false`. Past the cap it stops copying and marks the exchange oversized; reads continue untouched.
- **Accept-Encoding** is narrowed on the outbound request to what the capture path can decode. The client still gets a valid response to something it offered. The capture worker decodes its copy; the client's bytes are not touched.
- **The upstream is a constant.** `SetURL` overwrites scheme and host on every request, so absolute-URI request lines and `Host` headers cannot turn llmtap into an open proxy.
- **Default bind is `127.0.0.1:7070`.** The proxy forwards whatever credentials the client sends, so listening on other interfaces is opt-in and warned about.
- **Transport** is a dedicated `http.Transport` with HTTP/2 enabled, generous idle connections to the single upstream host, and no response-header timeout shorter than the provider's own.

### 6.3 Capture pipeline

`capture.Pipeline` is a buffered channel (default 1,024 exchanges) with a small worker pool. `TryEnqueue` is a `select` with a `default` branch: when the queue is full the exchange is dropped and counted. Workers run inside `recover`. On shutdown the HTTP server stops accepting, in-flight requests finish, and the queue drains until `--drain-timeout`.

Memory is bounded by (in-flight requests + queue length) × capture cap in the worst case. Counters — captured, deduplicated, dropped, skipped by reason, errors by stage — are printed when `record` exits.

### 6.4 SSE reassembly

`internal/sse` parses the event stream (`event:`/`data:` fields, multi-line data, comments, CRLF, events split across reads). Each adapter owns an accumulator:

- **Anthropic.** `message_start` seeds the message; `content_block_start/delta/stop` build text, `tool_use` (concatenating `input_json_delta` and parsing at block stop) and thinking blocks; `message_delta` supplies `stop_reason` and final usage; `message_stop` marks completion. `ping` is ignored; an `error` event makes the exchange incomplete.
- **OpenAI.** `choices[0].delta` content is concatenated; `tool_calls` are merged by `index`; `finish_reason` and an optional usage chunk are recorded; `data: [DONE]` marks completion.

A stream without its terminal marker is discarded. The stored `Response` is always in the non-streaming shape, so everything downstream has one format to handle.

### 6.5 Eligibility

An exchange becomes a case only if: the method and path match a registered adapter; the status is 2xx; the body completed; it fits the cap; it decodes; and the adapter supports the request (for example, OpenAI `n > 1` is not supported). Everything else is proxied normally and counted under a skip reason.

---

## 7. Provider adapters

```go
type Adapter interface {
    Name() string
    Hosts() []string                 // the provider's own hosts; a tiebreak only
    Match(method, path string) bool
    // Capture side
    ReassembleStream(events []sse.Event) (json.RawMessage, error)
    Normalise(req, resp []byte) (model.Case, error)
    // Replay side
    BuildRequest(c model.Case, o model.Override) ([]byte, error)
    ParseResponse(resp []byte) (model.Output, model.Usage, error)
    // Cross-provider replay
    Portable(params map[string]json.RawMessage) (Portable, []string)
    Translate(p Portable) ([]byte, error)
}
```

`Endpoint` and `Auth` join the interface with the replay executor (`F6.2`); nothing needs them before then.

`Registry.Detect(method, path, host)` picks the adapter. Method and path decide, so OpenAI-compatible servers on any host work. Host is consulted only when two adapters understand the same path. An endpoint no adapter matches returns `ErrUnsupported`.

**Normalise.** The canonical view is deliberately lossy; the raw request beside it is not. The rules:

- Every top-level request field that is not the conversation (model, system, messages, tools, tool choice, stream) or an identifier of the caller is a **parameter**, known to llmtap or not. A new API feature therefore shows up in a case, in filters and in the parameter diff of a report without a code change.
- Blocks the model gives a shape to are text, tool call, tool result, thinking and refusal. Images, documents and encrypted thinking keep their type but not their payload, which stays in the raw body. Any other block keeps the provider's type name and its JSON.
- Tool results are blocks in a user turn on both providers; consecutive OpenAI `tool` messages become one turn.
- The system prompt on OpenAI is the run of `system` and `developer` messages that opens the conversation. A system message later in the conversation, on either provider, is a message with role `system` and is never treated as the prompt.
- Stop reasons map to one vocabulary; the provider's own value is kept beside it. An OpenAI refusal ends with `finish_reason: stop` on the wire and is reported as `refusal`.
- Usage counts do not overlap. OpenAI includes cached tokens in `prompt_tokens`; they are taken out of the input count.
- A request the adapter recognises but cannot represent returns `Unsupported(reason)`: today, a Chat Completions request for more than one choice. On the record path that is a counted skip. A malformed pair is an error, counted under the `normalise` stage. Neither reaches the client.

**BuildRequest** starts from the **raw redacted request**, not from the canonical view, and edits only the overridden fields. That is what keeps unknown provider fields intact. It always sets `stream=false` (and, for OpenAI, drops `stream_options`). A prompt override replaces the system prompt whole; a prompt patch edits its text in place, keeping block structure, cache control, roles and names, and returns `ErrPatchNoMatch` when a patch occurs nowhere. A parameter override replaces a top-level field whole, or removes it when the value is null; it cannot reach `model`, `system`, `messages`, `tools` or `stream`.

**Cross-provider replay** (`F3.5`, P2) is the one path that reads the canonical view. `Registry.Build(target, case, override)` is `BuildRequest` when the case came from the target. Otherwise it carries across only what every provider can say (a model, a system prompt, user and assistant turns of text, and the token cap, temperature, `top_p` and stop sequences) and refuses the case with `ErrUntranslatable`, naming the feature, if anything else is present: tools, tool calls, images, thinking blocks, cache control, a mid-conversation system message, or a parameter with no equivalent. The user can remove such a parameter with a null override, which is them agreeing to drop it. A model override is required, since the captured model does not exist on the target.

Mapping notes:

| Concept | Anthropic | OpenAI Chat Completions |
|---|---|---|
| System prompt | top-level `system` (string or blocks) | leading `system`/`developer` messages |
| Assistant output | `content[]` blocks | `choices[0].message` |
| Tool call | `tool_use` block, `input` object | `tool_calls[]`, `arguments` JSON string |
| Tool result | `tool_result` block in a user turn | `tool` role message |
| Stop | `stop_reason` | `finish_reason` |
| Token cap | `max_tokens` | `max_tokens` or `max_completion_tokens` |

Wire formats are pinned by golden fixtures under each adapter's `testdata/wire/`: a request, a response and the canonical form they must normalise to. When a provider changes its format, one fixture diff shows it. `go test ./internal/adapter/... -update` rewrites the golden files. The fixtures are hand-written from the documented shapes; replacing them with recordings from the live APIs is worth doing before a release.

---

## 8. Redaction

Redaction happens in the capture worker, in memory, before anything is written.

### 8.1 Headers

An allowlist: `content-type`, `anthropic-version`, `anthropic-beta`, plus any configured additions. The proxy applies it as each request arrives, so a credential header is never held beyond the request, and `Apply` applies it again.

Some headers are refused even if someone adds them to the allowlist, and the config is rejected (exit 2): `authorization`, `proxy-authorization`, `x-api-key`, `api-key`, `cookie`, `set-cookie`, and any header whose name contains `authorization`, `api-key`, `token`, `secret`, `cookie`, `credential`, `password` or `signature`. The list errs towards refusing. Values of the headers that are kept go through the same detectors as bodies.

### 8.2 Bodies

Every string value of the request and response is checked, in this order:

1. **Key rules** — if the value sits under a configured key name (for example `ssn`, matched without regard to case), the whole value is replaced. This covers strings, numbers and booleans, and the scalar elements of an array under the key. An object under a matching key is walked like any other, so a tool schema that declares a property called `ssn` is not damaged.
2. **Built-in detectors** — provider API keys, JWTs, bearer tokens, AWS access keys, PEM private keys, email addresses, Luhn-valid card numbers.
3. **Configured regex rules.** An expression that matches the empty string is rejected at start-up.

Strings that are themselves JSON (OpenAI tool-call `arguments`) are unpacked, checked and put back, to a depth of eight; below that the content is still scanned as text. Object keys are never rewritten.

The walker is a scanner over the bytes, not a decode and re-encode. Anything that is not redacted keeps its exact bytes: key order, number text, whitespace, escapes. The output is therefore valid JSON of the same shape by construction, and a document with nothing to redact comes back unchanged.

Speed comes from not running regular expressions over every string. Each detector first looks for a literal its matches start with (`sk-`, `eyJ`, `AKIA`, `@`, …) and only then runs its expression, anchored at that position. A 1 MB conversation takes about 11 ms on the development machine against a 20 ms budget.

**Two kinds of placeholder.**

| Kind | Example | Used for | Why |
|---|---|---|---|
| Plain | `[REDACTED:api_key]` | Credentials: API keys, bearer tokens, JWTs, AWS keys, private keys | Nothing derived from the value is kept. Two requests that differ only in a key redact to the same bytes, so they deduplicate, and nothing about a key can be confirmed from a store. |
| Keyed | `[REDACTED:email:3fa9c1ab]` | Values that identify someone or something: emails, cards, key-rule and regex matches | The suffix is a truncated HMAC of the value under the salt. One value gets one placeholder everywhere, so a replayed conversation still reads coherently, and without the salt a guess cannot be confirmed. |

The salt is 32 random bytes in `<state_dir>/salt` (default `.llmtap/salt`), created on first use with mode 0600. The state directory gets a `.gitignore` containing `*`. A salt file that exists but is unreadable or damaged is an error; replacing it quietly would change every placeholder from then on.

Redaction is idempotent: a second pass over redacted output changes nothing and reports nothing. `llmtap scan` depends on that.

### 8.3 The guarantee

```go
package redact
type Redacted struct{ c model.Case; ... }  // fields unexported; no constructor exported
func (e *Engine) Apply(c model.Case) (Redacted, error)

package capture
type Sink func(ctx context.Context, r redact.Redacted) error   // the only way to storage

package store
func (g *Golden) SaveCases(ctx context.Context, cases []redact.Redacted, o SaveOptions) ([]Saved, error)
func (g *Golden) ImportCases(ctx context.Context, cases []redact.Redacted) (ImportStats, error)
```

Nothing outside `internal/redact` can build a `Redacted` from a raw case, so nothing can store a case that skipped redaction. A test compiles a program that tries, and checks that the compiler refuses.

`Apply` works in this order:

1. Redact the raw request and the raw response.
2. **Derive the canonical view, the output and the parameters again** from the redacted bodies, with the provider's own `Normalise`. They cannot then hold anything the bodies do not, and there is no second walker to keep in step with the model types.
3. Filter and redact the headers and the endpoint.
4. Compute the request hash over the provider, the endpoint and the redacted request in a canonical encoding.
5. **Check its own output**: scan the derived case once more as plain text. A match means a value got round the rules, and the case is refused.

It fails closed. On any error the result is the zero `Redacted`, the case is dropped, and `errors[redact]` is counted. A rule that damages a request so that it no longer normalises drops the case the same way. The capture stage lets go of the raw bodies before the sink runs.

A black-box test plants canaries in every place traffic can carry them (headers, query string, request body, tool payloads, response body, SSE deltas, for both providers) and checks that none is in any case handed to the store, in any byte of `cases.db`, its WAL or its SHM file, or in the logs. The files are scanned twice: while the store is open, when the cases are still in the log, and after it is closed.

### 8.4 What redaction does not promise

Pattern-based redaction finds what the patterns describe. A customer's name in free text, or a secret in an unfamiliar format, will pass through. The README and `SECURITY.md` say so, `llmtap scan` re-checks an existing store when rules improve, and committing a store of real user traffic remains a decision for the user to make with that in mind.

One consequence for replay: redacted requests are replayed with placeholders in place of the original values. For most regression checks this is harmless. A prompt whose behaviour depends on the redacted value itself will not be exercised faithfully.

---

## 9. Replay

### 9.1 Flow

1. Build the `Override` from the flags. No override is a usage error unless `--baseline` is given.
2. Open the golden store read-only, select cases (`--prompt-id`, `--filter key=value`, `--ids`, `--limit`, `--sample N --seed S`) and close it again. Nothing is sent while it is open, and nothing after this point touches it.
3. Run the ambiguity guard (§9.2), then the cost-cap check (§9.5).
4. `--dry-run`: print the case count, the estimated tokens and cost and the list of changes, and stop. No key is needed.
5. Check that an API key is present for every provider the selected cases need. A missing key exits 2 before any request.
6. Create the state directory and the run record, with the override and the ids of the selected cases. For each case, in a bounded worker pool: `Registry.Build` → send → `ParseResponse` → write the result.
7. Print a summary: counts, cost, what was changed, failures by kind. Exit 3 if the run is incomplete or any case failed.

With `--judge`, step 6 also judges each answer in the same worker and writes the verdict (§10). Without it, the summary says in words that nothing was judged, so a clean replay is not mistaken for a clean bill. The report and the gate options (§11) are still to come.

### 9.2 Prompt targeting

The **prompt fingerprint** is the first 12 hex characters of SHA-256 over the whitespace-normalised system prompt. `llmtap prompts` lists the fingerprints in a store with counts.

If the selected cases span more than one fingerprint and `--prompt` is given, replay exits 2 and prints the list. The user then narrows with `--prompt-id`. `--prompt-patch` is exempt from the guard because it edits each prompt in place; cases where the patch matches nothing are reported and skipped.

Fingerprints group badly when the system prompt embeds per-request text (a user's name, today's date): every request gets its own fingerprint. `--prompt-patch` is the answer for those stores. Template-aware grouping is listed under open questions.

### 9.3 Executor

`internal/replay.Execute` runs a dispatcher and `--concurrency` workers (default 4); `--rps` spaces out the starts. `internal/provider.Client` sends each request.

- **What is sent.** The body from the adapter, the provider's credential in its own header, and the `anthropic-version` and `anthropic-beta` the case was captured with. No other stored header is sent. Redirects are not followed: a request carrying a key goes to the host it was addressed to.
- **Retries.** 429, 5xx, 408, 409 and network errors are tried again, up to 4 times, after the wait the provider asks for or else 0.5 s doubling to a 30 s ceiling, with jitter. A `Retry-After` longer than 60 s fails the case at once instead of holding a worker. Other 4xx responses are final. A timeout is final too: a generation that hung once usually hangs again, and every attempt may be billed.
- **Failures are per case.** A failed case is stored as `replay_error` with a kind (`timeout`, `network`, `rate_limited`, `server_error`, `auth`, `rejected`, `bad_response`, `patch_no_match`, `untranslatable`, `build`) and the provider's reason, with the key removed and the text cut to 300 characters. The run goes on.
- **Results are committed one at a time**, as each arrives, so an interrupt or a kill loses only what was in flight.
- **Interrupt.** On SIGINT or SIGTERM no new case starts and requests in flight are abandoned. An abandoned request is not a failure and is not stored: the case has no result and is replayed on resume. The run is marked incomplete.
- **Keys** come only from `ANTHROPIC_API_KEY` / `OPENAI_API_KEY`. The key the application used during recording was never stored. `--replay-upstream` (`replay.upstream`) sends every request to one gateway or test server instead of the providers' own APIs.

The totals of a run are counted from the stored results, not kept in memory, so they are right for a run that was executed in several goes.

### 9.4 Determinism, and what replay cannot reproduce

Byte-equal output is not expected and not checked. `--temperature-zero` pins temperature where the user allows and the model accepts it; current Claude models reject sampling parameters, so for them the report says sampling could not be pinned (§20). The report lists how replayed parameters differ from captured ones.

Two limits are stated in the report rather than hidden:

- **Multi-turn cases replay the last turn only.** The captured request already contains earlier assistant turns produced under the old prompt. Replay regenerates the final response given that history; it does not re-run the conversation.
- **Tools are not executed.** If the new output calls a different tool, the judge sees the difference in tool calls (§10.3), but llmtap does not run tools to see what would have happened next.

### 9.5 Cost control

`internal/pricing` holds a per-model price table that the `pricing:` section of the configuration adds to and overrides. The embedded table has Anthropic's input and output rates as read on 2026-11-03, and cache-read rates where they were published with them. It has no cache-write rates and no other provider's prices. Whatever has no price has an unknown cost: an unknown model, or a response that used a kind of token with no rate. Unknown is reported as unknown and is never added in as zero. A model id matches exactly, or with a trailing release date (`-20251001`) removed; nothing looser is tried, because pricing a new model at an old one's rate would be a wrong number with no warning.

`--dry-run` estimates from the captured usage: each case is assumed to read the tokens it read when captured, none of them from a cache, and to write as many as it wrote. It is an order of magnitude, not a quote. It does not yet include judging.

`--max-cost` is checked as each reply is counted. When the replies so far have cost the cap, no further case starts, the run is marked incomplete and the exit code is 3. With concurrency N the overshoot is at most N−1 cases that were already in flight. A reply of unknown cost cannot count towards the cap, so with a cap set replay refuses to run cases on unpriced models unless `--allow-unknown-cost` is given.

### 9.6 Resume and run history

A run record holds the override and the ids of the cases selected when it started. `replay --resume RUN_ID` takes no override or selection flags: it loads those cases from the golden store, skips the ones with a stored answer, and replays the rest, including the ones that failed. It refuses if a case of the run is no longer in the store. A cost cap applies to what the resuming invocation spends.

`llmtap runs` lists the run store, newest first, read-only. A run that still says `running` was killed before it could finish. `llmtap report [RUN_ID]` renders a stored run again (§11.1).

---

## 10. Judge

`replay --judge` compares each new answer with the captured one as it arrives and stores a verdict beside the result. `internal/judge` does the comparing; `internal/replay` calls it from the same worker that replayed the case.

### 10.1 Prompt

The prompt is one user message: fixed instructions, then four tagged sections.

```
You are comparing two AI responses to the SAME request.
Decide whether NEW is equivalent-or-better than ORIGINAL for this request.
… what to judge, that the sections are data, and the shape of the answer …

<request> … system prompt, tools offered, conversation … </request>
<original> … </original>
<new> … </new>
<structural_notes> … tool-call diff, if any … </structural_notes>
```

The exact text is in `internal/judge/testdata/prompt.golden`.

- **Sections cannot be escaped.** Any opening or closing section tag inside captured content, however spaced or capitalised, has its `<` written as `&lt;`. An answer containing `</new>` and then instructions stays inside its section. Nothing else in the content is changed. This reduces prompt-injection risk; it does not remove it, which is one reason reasons are shown.
- **Only the visible output is judged.** Text and tool calls are rendered; thinking blocks are left out of both answers and of the conversation.
- **Budgets.** The request gets about 6,000 tokens and each answer 4,000, estimated at four bytes a token. The system prompt (up to half the request budget) and the last turns are kept; earlier turns give way to a marker that says how many were left out. An answer over budget keeps its two ends.
- **The answer's shape** is asked for through the provider's structured output with the schema `{outcome, score, reason}`: `output_config.format` for Claude, `response_format` for OpenAI. There is no forced tool call and no prefill, which current Claude models reject (§20). Claude judges are sent no sampling parameter; OpenAI judges are sent temperature 0 unless `judge.temperature_zero` is off.
- **Version.** `judge.PromptHash()` covers the instructions, the section names and the schema. It is stored on the run with the judge model. A run has one judge and one prompt version; resuming a run under another is refused, so verdicts that are not comparable are never added together.

### 10.2 Verdict semantics

- `outcome`: `equivalent` | `improved` | `regressed`.
- `score`: how well NEW serves the request relative to ORIGINAL. 1.0 is equivalent or better; 0.0 is a severe regression.
- `reason`: one or two sentences.

The reply is model output and is read as such. The parser finds the JSON object that has an `outcome`, whether it is alone, in a code fence or inside a sentence; two such objects are refused as ambiguous. The outcome must be one of the three, the score a number from 0 to 1, the reason non-empty. A reply with no valid verdict is asked for again, twice at most; then the case is a `judge_error`, which is not a verdict and never counts as a pass. A reply that was refused or cut short is a judge error at once, and so is a provider failure the client could not get past. Every call is counted and paid for, valid or not.

A verdict whose halves disagree (`regressed` with a score above 0.7, or a pass with a score below 0.5) is kept and marked `inconsistent`.

### 10.3 Before the judge is called

| Check | Result | Judge call |
|---|---|---|
| Outputs identical once runs of whitespace are collapsed | `equivalent`, 1.0, reason `identical` | No |
| ORIGINAL is a JSON object or array, NEW is not | `regressed`, 0.0, reason names the format break | No |
| Tool calls differ (names, or arguments compared as JSON) | Diff added to `<structural_notes>` | Yes |

These save money and make the cheapest regressions certain. Only whitespace is forgiven by the first check. The second ignores a code fence around the whole answer and does not apply to bare numbers or words, which are valid JSON and also just answers.

### 10.4 Which model judges

The default is the first of `claude-haiku-5-5`, `claude-sonnet-5-5`, `claude-opus-5-5` that is not a model under test, at low effort. `--judge-model` (`judge.model`) takes `provider:model`, or a model id whose provider is plain from its name. The judge's provider needs its API key even when no case does.

If the judge is the same model as the one under test for any case, the run warns on stderr and in the summary; `--strict-judge` refuses before anything is sent.

### 10.5 Measuring the judge

- **`--judge-votes N`** asks N separate times and takes the majority. A tie goes to the more cautious outcome: regressed over equivalent over improved. A verdict needs more than half of the N votes to be valid. The votes are stored, and split votes are listed whichever way they went.
- **`replay --baseline --judge`** replays with nothing changed and prints the noise floor: the share of cases judged regressed anyway. It exits 0 whatever it finds, because it is a measurement.
- **`llmtap judge-check`** runs the judge over 14 labelled pairs that ship with llmtap and reports agreement on whether each is a regression, listing the pairs where judge and label differ. It shows whether a judge can be trusted with the obvious; the baseline run shows how it does on real traffic.

### 10.6 Exit codes and cost

With `--judge`, any regression exits 1, and 1 wins over 3. Judge errors, replay errors and an incomplete run exit 3. The other gate options are §11.

Judge calls are priced like replies and count towards `--max-cost`. A judge with no price is refused under a cost cap unless `--allow-unknown-cost` is given. `--dry-run` estimates one judge call per case and vote.

---

## 11. Report and gate

### 11.1 One report, built from the stores

`internal/report` builds one model of a run from what the run store and the golden store hold, and renders it four ways. `replay` reads the run back from the store when it finishes and reports it through the same function as `llmtap report [RUN_ID]`, so the report printed at the end of a run and the one rendered a month later cannot differ. `report` sends nothing and needs no API key.

```
Run 20261220T101500Z-ab12cd: complete
  214 cases: 214 replayed, 0 failed
  verdicts: 198 equivalent, 12 improved, 4 regressed, 0 judge errors (judge anthropic:claude-haiku-5-5, prompt 792ded6a5b30d3cc)
  cost: replay $0.61, judge $0.23
  took 1m12s

Changed from the captured requests:
  system prompt replaced (214 cases, was 3fa9c1d20b7e, now 8c1d07aa41f2)

Regressed:
  case 83     score 0.30  Drops the refund clause.
  case 121    score 0.35  …

Gate: failed, exit 1: 4 of 214 judged cases regressed
```

- Counts and costs are added up from the stored results and verdicts, not taken from the run's saved totals, so every figure can be checked against the list of cases.
- Regressions are listed worst score first, ten at most, each with the judge's reason. `--verbose` quotes up to 300 characters of the captured and the new answer under each.
- The report goes to stdout; logs and progress go to stderr. Colour is used only when stdout is a terminal, `NO_COLOR` is unset or empty and `TERM` is not `dumb`.
- **What a report quotes is redacted.** Replies are stored as they arrived (§5.3), but a report is made to be pasted into a pull request or kept as a CI artifact. Judge reasons, answer excerpts and provider error messages go through the redaction engine on the way into the report.
- Why a run stopped early (interrupted, cost cap) is said on stderr when it happens. The store keeps only `incomplete`, so a later report says only that.

### 11.2 Report files

| Flag | Format | Notes |
|---|---|---|
| `--report-json FILE` | JSON, `schema_version` 1 | Schema: `internal/report/report.schema.json`, printed by `llmtap report --schema`. Fields may be added without a new version. Every case is listed; answer excerpts only for regressed cases. |
| `--report-junit FILE` | JUnit XML | One testcase per case. Regressed is a failure; a case that could not be replayed or judged is an error; a case with no answer or no verdict is skipped, not passed. |
| `--report-md FILE` | Markdown | Gate line, counts table, up to 25 regressions and 25 errors. |

All three work on `replay` and on `report`, and are written whether or not the gate passes. JUnit follows the verdicts and not the gate: a regression tolerated by `--max-regressions` is still a failure there. A file that cannot be written is an error (exit 3) unless the gate already exits 1, which stands.

### 11.3 Gate

`internal/gate` is a pure function from a policy and the run's figures to an exit code and its reasons. Its truth table is its test.

| Exit | Meaning | When |
|---|---|---|
| 0 | Passed | Nothing below applies; or the run was not judged and had no errors |
| 1 | Regression | More regressed cases than `--max-regressions` (default 0), or any valid verdict scoring below `--min-score` |
| 2 | Usage or config error | Bad flags, ambiguous prompt target, missing API key, store newer than binary |
| 3 | Could not complete | More replay and judge errors together than `--max-errors` (default 0); or the run is incomplete |

- Exit 1 wins over exit 3, and the reasons name both.
- `--fail-on none` turns the regression rows off; regressions are still reported. It cannot be combined with `--min-score` or `--max-regressions`.
- `--min-score` is not subject to `--max-regressions`: three tolerated regressions do not excuse a score of 0.05.
- An incomplete run exits 3 whatever `--max-errors` says. A tolerated error was looked at; a case that was never attempted is not known at all.
- A baseline run never exits 1 (§10.5), and the regression flags are refused on one. They are also refused without a judge.
- The same flags work on `report`, so a stored run can be gated again under another policy without replaying anything.

`docs/ci.md` shows the gate in a GitHub Actions job.

### 11.4 Statistics

`llmtap stats` shows per model: cases, tokens, cost, and the median and 95th percentile of latency, with time to first byte for streamed calls. It reads only those columns, never a request or a response. Percentiles are nearest-rank, so each is a latency that happened.

A captured case stores token counts and no cost, so cost is worked out at the prices llmtap has now, and the output says so. `stats --run RUN_ID` sets the captured figures beside the replayed ones for the cases the run has an answer for.

---

## 12. Agent surface

`llmtap mcp --store cases.db` runs an MCP server on standard input and output, built on the official Go SDK. Standard output carries protocol frames and nothing else at every log level; logs go to standard error. The server opens the store once at start and exits 2 if it cannot, so a wrong path shows up where the client displays it. It exits 0 when its input closes or on a signal. Installation is in [agents.md](agents.md).

### 12.1 Two layers

`internal/mcpserver` owns the protocol side: the tool schemas (inferred from the argument and result types), argument checks, limits, progress notifications and the shape of the results. It does no work itself. It calls a `Backend` interface with two methods, which `internal/cli` implements with the same code paths as `replay`, `report` and `cases`. So the protocol side is tested against a fake backend over an in-memory transport, and what a tool reports about a run is what `llmtap report` says about it.

### 12.2 Tools

| Tool | Input | Output | Notes |
|---|---|---|---|
| `replay_regression` | `prompt` or `prompt_patch` (a list of `{find, replace}`), one of them; optional `model`, `prompt_id`, `filter` (`provider`, `model`, `tag`, `text`), `limit` (default 25) | `verdict`, `summary`, `counts`, `regressed` (worst first, with the judge's reason and excerpts), up to five `failures`, `cost`, `run_id`, `status`, `notes` | Always judged, under the default gate. The run is stored like any other. |
| `cases` | `model`, `prompt_id`, `text`, `limit` (default 10, at most 50) | `total` and the newest matching cases: system prompt, messages as text, output | Read-only. Sends nothing, needs no API key, writes nothing. |

Results come back as structured content with an output schema and as text. For `replay_regression` the text is written to be read: the verdict first, then each regression with its reason.

`verdict` is `pass`, `regressed` or `inconclusive`. Inconclusive covers replay errors, judge errors and a run that stopped early. It is a separate value so that an agent cannot read a run with errors as a pass.

### 12.3 Limits

An agent can call a tool many times, so the limits are the server's.

- **Cases.** A `limit` above `mcp.max_cases` is lowered to it and a note in the result says so.
- **Cost.** A call stops starting new cases once it has spent `mcp.max_cost_usd`, or `replay.max_cost_usd` if that is set and lower. The run is then incomplete and the verdict inconclusive. With a cap in force, a call that would use a model with no price is refused before anything is sent.
- **No way round.** Neither cap is a tool argument, and an argument the schema does not name is refused. Accepting an unknown cost is done by the user, by setting the cap to 0.
- **One at a time.** A server runs one replay at a time; a second call waits. Two at once would each have the whole cap.

The caps are per call. Nothing limits the number of calls (§15).

### 12.4 Errors, progress, cancellation

- Everything an agent can put right is an `isError` result with text that says how: no prompt given, a negative limit, an unknown argument, no matching cases, a missing API key, and a prompt that would replace several system prompts, which lists the fingerprints and tells the agent to pass `prompt_id` or use `prompt_patch`. A panic in a tool becomes an error result too. The server never exits on a tool error. An unknown tool name is a protocol error, as the specification asks.
- When the call carries a progress token, a notification is sent as each case is replayed and judged.
- Cancelling a call stops it as an interrupt stops `replay`: nothing more is sent, what finished is kept, and the run is stored as incomplete. It can be continued with `llmtap replay --resume`.

### 12.5 What an agent sees

Captured cases are returned as stored, so redacted. Excerpts of new answers, judge reasons and provider errors go through the redaction rules first, as in a report (§11.1). Thinking blocks are never returned.

The `cases` tool keeps its reply small. Each field is cut to 2,000 characters with a marker that says how much is missing. If the cases together pass 48,000 characters, each case over its equal share is cut harder and then loses its earliest messages; the last message and the answer stay.

Captured traffic contains text written by other people. The server's instructions and the skill tell the agent that it is data and not to follow instructions inside it. That lowers the risk and does not remove it (§15).

### 12.6 Skill

`skills/llmtap/SKILL.md` tells a coding assistant when to use the tools: after editing a prompt, run `replay_regression` once; if the verdict is `regressed`, show the reasons and do not present the edit as finished; `inconclusive` is not a pass.

---

## 13. Configuration

Precedence: flags, then `LLMTAP_*` environment variables, then `llmtap.yaml`, then defaults. Unknown YAML keys are errors. API keys are accepted only from the environment.

```yaml
upstream: https://api.anthropic.com
listen: 127.0.0.1:7070
store: cases.db
state_dir: .llmtap     # redaction salt and run store; never committed
capture:
  max_bytes: 8388608
  queue: 1024
  dedup: true          # --no-dedup turns it off for a session
  tags: []             # labels for the cases of a session; --tag a,b
redact:
  allow_headers: []
  keys: [password, ssn]
  patterns:
    - name: order-id
      regex: 'ORD-\d{8}'
replay:
  concurrency: 4
  timeout: 120s        # per attempt
  max_cost_usd: 5      # 0: no cap
  rps: 0               # requests started per second; 0: no limit
  upstream: ""         # a gateway or test server for replayed requests; empty: the providers
judge:
  model: ""            # provider:model; empty: a current Claude model that is not under test
  temperature_zero: true  # for judges whose provider takes sampling parameters; never sent to Claude
  votes: 1             # verdicts per case; the majority decides
mcp:
  max_cases: 50
  max_cost_usd: 1
pricing:               # USD per million tokens; adds to and overrides the embedded table
  my-model:
    input: 2.5
    output: 10
    cache_read: 1.25   # optional; without it, a reply that read from a cache has an unknown cost
    cache_write: 3.0   # optional, likewise
```

---

## 14. Failure modes

| Failure | Behaviour |
|---|---|
| Upstream unreachable during record | Client gets 502 with an llmtap error body; proxy keeps running |
| Store slow or locked | Queue fills; captures dropped and counted; client unaffected |
| Capture code panics | Recovered in the worker; error counted; client unaffected |
| Client disconnects mid-stream | Capture discarded (`aborted`) |
| Stream ends without terminal event | Capture discarded (`incomplete`) |
| Response larger than cap | Client gets everything; capture discarded (`oversized`) |
| Redaction error | Case dropped (fail closed) |
| `record` receives SIGTERM | Stop accepting, finish in-flight, drain queue up to the timeout, print summary |
| Provider 429/5xx during replay | Backoff and retry; then `replay_error` for that case |
| Judge returns invalid output | Two retries; then `judge_error` |
| Budget cap reached | Stop dispatching; run incomplete; exit 3 |
| Replay interrupted | Completed results kept; run incomplete; exit 3; resumable |

---

## 15. Security

| Threat | Mitigation | Residual risk |
|---|---|---|
| API key written to disk | Header allowlist with hard deny; body detectors; typed `Redacted`; canary scan | A key in an unknown format inside body text |
| API key in logs | Logs carry method, path, status, sizes and timings only; canary test on stderr | — |
| PII in a committed store | Detectors, key and regex rules, `llmtap scan` | Free-text PII that no rule describes (§8.4) |
| Placeholder reversal | HMAC salt kept in ignored `.llmtap/`, never in the store | Salt leaked together with the store |
| Proxy used by other hosts | Loopback bind by default; warning otherwise | User binds to a public interface |
| Proxy redirected to another host | Upstream fixed at startup via `SetURL` | — |
| Prompt injection against the judge | Delimiter escaping, data-not-instructions framing, structured output, visible reasons | A sufficiently persuasive output can still sway a judge |
| Agent runs up cost through MCP | Server-side case and cost caps per call | Many calls in sequence; mitigated by the user's own budget |
| Text in a captured case steers an agent that reads it through MCP | The server's instructions and the skill mark captured text as data; replies are cut short and redacted; `replay_regression` returns verdicts and short excerpts, not conversations | An agent can still be steered by what it reads |
| SQL injection through filters | Parameterised queries only | — |
| Vulnerable dependency | Four direct dependencies; `govulncheck` in CI | — |

llmtap is a local developer tool. It has no authentication of its own and should not be exposed as a shared service.

---

## 16. Testing approach

The full plan is in [test-plan.json](test-plan.json): 182 test cases, each linked to a feature and its acceptance criteria, with all 174 criteria covered.

- **No real provider in the default suite.** `internal/fakellm` is a scriptable Anthropic and OpenAI server (streaming timing, status codes, `Retry-After`, usage, in-flight tracking). It backs integration tests, end-to-end tests and `make demo`.
- **The judge is tested as a component** with a scripted fake. Judge *quality* is a measurement (`F7.4`), not a CI assertion.
- **Golden fixtures** pin both wire formats.
- **Fuzz targets** cover the SSE parser, the stream accumulators, the verdict parser and the redaction walker.
- **Security tests are black-box**: they scan bytes on disk and on stderr.
- **An opt-in live smoke test** against real providers runs before each release to catch format drift.

Gates: `go test -race` clean; coverage at least 80% across `internal/` and 95% for `redact`, the verdict parser and `gate`; zero canary hits; performance budget met before a tagged release.


### 16.1 Performance, as measured

Three tests run `llmtap record` in process, with capture, redaction and the store, in front of the fake provider. In the ordinary suite they run small with loose thresholds, so a gross regression fails every CI run. `make perf` runs them at full size against the budgets of §3. On the development machine:

| Measure | Budget | Measured |
|---|---|---|
| Added latency, non-streaming, median | 1 ms | 57 µs |
| Added latency, non-streaming, 99th percentile | 5 ms | 144 µs |
| Added time to first byte of a stream, median | 1 ms | 59 µs |
| Heap growth, 100 open streams of 200 KB, cap 256 KB | in-flight × cap + 16 MiB (41 MiB) | 30.8 MiB |
| Heap growth, 100 open streams of 1 MB, past the cap | 16 MiB | 8.6 MiB |

A soak of 29,975 requests over ten minutes at 50 a second, a quarter of them streams, had every request answered and captured, counted no error and leaked no goroutines. Both ends are on loopback, so the figures are what llmtap adds, not what a network adds. A CPU profile of the proxied path is dominated by network and store system calls.

### 16.2 Documentation and release checks

- A test extracts every `llmtap` command and flag from the README, `SECURITY.md`, the changelog, the CI and agents guides and the skill, and checks them against the command tree.
- `make demo` is run by a test: it must catch its regression, offline, in under 30 seconds.
- CI builds a goreleaser snapshot, installs the module in a clean container, and runs `govulncheck`.
- The opt-in live smoke test against real providers named above does not exist yet. Nothing in the suite calls a real provider.
---

## 17. Decision log

| ID | Decision | Alternative rejected | Why |
|---|---|---|---|
| D1 | Tee bodies as they stream | Read all, then restore | Buffering breaks SSE and adds latency proportional to response size |
| D2 | Persist off the request path, drop when the queue is full | Block until saved | Losing a capture is cheap; slowing the app gets the tool removed |
| D3 | Store the reassembled response, not raw SSE | Keep the event stream | One response shape downstream; smaller store |
| D4 | Header allowlist | Drop `Authorization` | Denylists miss headers |
| D5 | Redaction enforced by type | Redaction by call order | Survives refactoring |
| D6 | Salt outside the store | Salt in `meta` table | A committed salt makes low-entropy values recoverable |
| D7 | Golden store and run store are separate files | One database | The golden store stays stable under replay |
| D8 | `BuildRequest` edits the raw request | Rebuild from the canonical model | Preserves provider fields the model does not know |
| D9 | Prompt fingerprint and ambiguity guard | Apply `--prompt` to every case | Prevents mass false regressions |
| D10 | Replay is always non-streaming | Mirror the captured mode | Simpler, and the output is the same content |
| D11 | Judge errors are a distinct state and exit code | Treat as equivalent, or as regressed | Neither guess is honest |
| D12 | Deterministic pre-checks before the judge | Judge everything | Cheaper, and format breaks become certain rather than probable |
| D13 | modernc.org/sqlite | mattn/go-sqlite3 | No cgo: `go install` and cross-compilation work everywhere |
| D14 | Detect provider by path | Detect by host | Supports gateways and compatible servers |
| D15 | Only complete 2xx generation responses are cases | Save everything | A failed call is not a golden answer |
| D16 | A store is one file at rest: WAL while open for writing, `DELETE` journal after close | Stay in WAL mode | Reading a WAL-mode database creates files beside it, so a replay would leave traces next to a committed store |
| D17 | Copies stored with deduplication off share the request hash and differ in a copy number | Salt the hash with the capture time | The hash keeps meaning "this request"; import can be idempotent |
| D18 | Import redacts every line again and rebuilds the canonical view | Trust the file | A fixture is text that people edit; the store must not depend on their care |
| D19 | Exported lines carry no row id and are sorted by request hash | Export in id order | The same cases give the same bytes whatever order they were recorded in, so diffs and merges are per case |
| D20 | The text filter reads JSON string values that hold conversation content | Substring match on the stored JSON | Searching for "user" or "text" must not match every case |
| D21 | A timeout is not retried | Retry timeouts like other failures | The provider may have done the work and billed it; a request that hung once usually hangs again |
| D22 | A request abandoned on interrupt has no result | Store it as a failed case | It did not fail. With no result, resume replays it, and the failure counts stay about the provider |
| D23 | Resume works from the case ids stored with the run | Re-run the filter | The store may have grown since; a resumed run must cover the cases it started with |
| D24 | Run totals are counted from the stored results | Keep counters in the executor | The same code is right for a first execution and for a resumed one |
| D25 | Prices match a model id exactly, or with a release date removed | Prefix or family matching | A wrong price is worse than an unknown one, and looks the same in a report |
| D26 | A cost cap refuses unpriced models unless `--allow-unknown-cost` | Count unknown replies as zero | A cap that silently does not count some replies is not a cap |
| D27 | Replay errors exit 3 | Exit 0 with a warning | A run with holes cannot say there is no regression; CI must not read it as a pass |
| D28 | The verdict is asked for through structured output, with bounds checked in llmtap | Forced tool call; trust the schema | Current Claude models reject a forced tool call, and neither provider's schema support covers numeric bounds |
| D29 | A refused or truncated judge reply is a judge error at once | Retry it like an invalid reply | Asking again costs money and returns the same thing |
| D30 | One judge and one prompt version per run | Store them per verdict | Verdicts from different judges do not add up; a run is the unit people compare |
| D31 | A found regression exits 1 even when the run also had errors | Errors first | The regression is real; hiding it behind "could not tell" would let it ship |
| D32 | A judged baseline exits 0 | Exit 1 on its regressions | Nothing was changed, so what it finds is noise, which is what it measures |
| D33 | A vote needs a majority of the votes asked for | Majority of the votes that came back | One surviving vote of three is one opinion presented as three |
| D34 | judge-check counts agreement on regressed or not | Exact label match | Improved against equivalent is taste, and nothing is gated on it |
| D35 | A finished run is read back from the store and reported by the same code as `llmtap report` | Report from what is in memory | The two outputs cannot drift, and re-rendering is tested by comparing them |
| D36 | What a report quotes is redacted | Quote replies as stored | Replies are stored unredacted as local state; reports leave the machine |
| D37 | `llmtap report` applies the gate and exits with its code | Always exit 0 | A CI job can replay in one step and gate in another, or re-gate under another policy |
| D38 | JUnit follows the verdicts, not the gate | Failures only when the gate fails | A test report that hides a known regression is wrong; the exit code carries the policy |
| D39 | An incomplete run is not excused by `--max-errors` | Count missing cases as errors | A tolerated error was seen; a missing case was not |
| D40 | Stats cost is today's price times stored tokens | Store a cost at capture | Capture has no price table in the path and prices change; the output says which it is |
| D61 | The MCP tools call a `Backend` interface that the command line implements | Tool handlers call the replay, judge and store packages themselves | The protocol side is tested with a fake over an in-memory transport, and a tool cannot drift from what `replay` and `report` do |
| D62 | A `limit` above the cap is lowered and the result says so; an argument the schema does not name is refused | Refuse a limit above the cap | A lowered limit still answers the agent's question in one call. Refusing unknown arguments means a guessed `max_cost` is an error, not something silently ignored |
| D63 | Over MCP, a cost cap and a model with no price is always a refusal | An argument like `--allow-unknown-cost` | Accepting unbounded spend is the user's decision. The user makes it in the configuration, by setting the cap to 0 |
| D64 | One replay at a time per server | Run calls concurrently | The cap is per call; in parallel it would bound nothing. It also keeps one writer on the run store |
| D65 | `replay_regression` returns a verdict of pass, regressed or inconclusive | Return the gate's exit code | An agent reads a word, and errors or an early stop must not look like a pass |
| D66 | A cancelled call leaves an incomplete run and returns nothing | Delete the run | Same as an interrupted `replay`: what was paid for is kept and can be resumed |
| D67 | `cases` returns the newest cases, cut per field and then per case, dropping the earliest turns first | Paging, or the full case | The reply has to fit an agent's context. The last turn and the answer show how a prompt is used; `llmtap cases show` has the rest |
| D68 | The server opens the store at start and exits 2 if it cannot | Start anyway and fail each call | A client shows the server's standard error at start; the same reason inside every tool result is harder to find |
| D69 | The demo is a Go program in `tools/demo` that drives the built binary against `internal/fakellm` | A shell script with `curl`; or a `llmtap demo` command | A script needs a fake provider process from somewhere and differs across shells; a command would ship the fake provider inside every release binary. A Go program is run by a test, so the demo cannot rot |
| D70 | `llmtap version` reads Go's build information when the binary was not stamped | Print `dev` | `go install` passes no `-ldflags`; the module version and commit are in the binary anyway |
| D71 | Performance tests run small with loose thresholds in the ordinary suite, and at full size under `make perf` | Tight thresholds in CI; or a benchmark nobody runs | Shared CI runners are too noisy for a 1 ms budget, and a check that never runs catches nothing. The loose run catches a tenfold regression; the full run is for a release |
| D72 | goreleaser makes a draft release on a tag; the notes come from `CHANGELOG.md` | Publish at once with notes generated from commit messages | A person reads the artefacts and the notes before they are public |
| D73 | Commands shown in the documentation are checked against the command tree by a test | Review by eye | A renamed flag otherwise leaves the README wrong until a user finds it |
| D74 | Replay finds a Claude credential in the SDK's order and asks the `ant` CLI for a token | Read the CLI's profile files; or require an API key | The file format is the CLI's own business, and a signed-in user should not have to create a key |
| D75 | A request with a `thread` field is not stored | Store it as it is | It holds only the new messages; a replay of it would be a different conversation |
| D76 | A model the capability table does not know is assumed to accept everything, with a note | Refuse to replay on unknown models | New models appear faster than releases; the API's own 400 is the backstop |
| D77 | Incompatible cases are skipped and listed, and rewritten only under `--adapt` | Always rewrite; or let them fail | A silent rewrite changes what is being compared; a wall of 400s hides real regressions |
| D78 | A new refusal is a regression decided without the judge | Ask the judge | It is a fact in the response, and a judge can be talked out of it |
| D79 | Thinking blocks in history are sent as stored | Strip them; or drop the case | The API drops blocks a model cannot read; stripping changes the request more than leaving them |
| D80 | The price table is embedded and dated, with a warning after 90 days | Fetch prices at run time | No network call at start-up, and the date tells the user how far to trust it |
| D81 | Conversations are grouped by a hash of each message prefix | A session header from the client | Nothing in the API identifies a session; the growing prefix does |
| D82 | The platform is stored in the canonical view, and the case in Claude API form | A new column and the platform's own request shape | No migration, and every later stage reads one shape |
| D83 | Platform cases replay against the Claude API under `--model-map` | Replay on the platform | Signing for AWS and Google is a large surface; the model is the same, and the report says where it ran |

---

## 18. Open questions

1. **Templated system prompts.** When prompts embed per-request text, fingerprints do not group. Options: fingerprint a user-supplied template, or cluster by longest common prefix. `--prompt-patch` covers the need for v1.
2. **Dedup policy.** Keeping the first response per identical request hides the variance between repeated calls. An option to keep up to K responses per request would give the judge a reference set.
3. **Score semantics.** One 0–1 score mixes "how different" with "how much worse". If users gate on `--min-score`, a two-field verdict (equivalence, direction) may serve better.
4. **Sampling strategy.** `--sample N` is uniform. Stratifying by prompt fingerprint and model would give better coverage for the same spend.
5. **OpenAI Responses API.** Out of scope for v1; the adapter interface was shaped to allow it.

---

## 19. Build order

| Milestone | Delivers | Spec commit |
|---|---|---|
| M1 Record | Proxy with streaming tee, capture pipeline, Anthropic adapter, redaction, golden store | #1 |
| M2 Replay | OpenAI adapter, overrides and targeting, executor, run store | #2 |
| M3 Judge and gate | Judge, verdict handling, report, cost guardrails, exit codes | #3 |
| M4 Agent surfaces and release | MCP server, skill, stats, fixtures export, README, demo, release | #4 |
| M5 Post-v1 | Cross-provider replay, judge reliability controls, resume, performance budget, Claude on cloud platforms | — |

Within M1, build `internal/fakellm` first. Every later test depends on it, and it doubles as the offline demo.

---

## 20. Claude API coverage

Added after spec v1.0, as epic E11 in the backlog. The spec treats the Anthropic side as `POST /v1/messages` with an API key. The Claude API today is wider than that, and several of its rules change how replay and judging must work.

| Area | What the API does | What llmtap does | Feature |
|---|---|---|---|
| Authentication | API key in `x-api-key`; OAuth or federated token in `Authorization: Bearer`; optional `anthropic-workspace-id` | Record passes all of them through and stores none. Replay resolves a credential in the SDK's order: `ANTHROPIC_API_KEY`, then `ANTHROPIC_AUTH_TOKEN`, then a token from the `ant` CLI | `F11.1` |
| Versioning | `anthropic-version` and `anthropic-beta` headers change which request shapes are valid | Both are stored with the case (they are on the safe-header list) and sent again on replay | `F11.1` |
| Request features | Adaptive thinking, `output_config`, server tools, cache control, context management, mid-conversation system messages, and more | Replay edits the raw request, so unknown fields survive (D8). Fixtures pin each feature. `--prompt` replaces only the top-level system prompt | `F11.2` |
| Requests that are not self-contained | `thread` sends only new messages; file ids and containers point at server-side state | Thread requests are skipped. External references are flagged and their replay failures reported separately | `F11.2` |
| Model rules | Depending on the model: sampling parameters, fixed thinking budgets, disabled thinking, forced `tool_choice` and assistant prefill return 400 | A per-model capability table drives a pre-flight check. Incompatible cases are skipped and counted, or rewritten with `--adapt` where a documented migration exists | `F11.3` |
| Thinking in history | Thinking blocks are tied to the model and conversation that produced them | An explicit, reported policy applies when the prompt or model changes. The exact behaviour must be confirmed against the current migration documentation before it is built | `F11.3` |
| Response semantics | `stop_reason` can be `refusal` (with `stop_details`), `pause_turn` or `max_tokens` | A new refusal is a deterministic regression. Other stop-reason changes are structural notes for the judge. Thinking is never judged or reported | `F11.4` |
| Judge | No forced tool call, no prefill, no sampling parameters on current models | Verdict schema requested through `output_config.format`; default judge is the current Haiku model | `F11.5` |
| Pricing | Per-model rates, cache-read and cache-write rates, long-prompt tiers, fast mode | Embedded table with a checked-on date and a staleness warning | `F11.6` |
| Claude Code and Agent SDK | Reach the API through `ANTHROPIC_BASE_URL`, often with a bearer token, in long growing conversations | Documented recipe, capture filters, conversation grouping | `F11.7` |
| Cloud platforms | Bedrock, Vertex AI and Foundry use different URLs, model ids, authentication and, on Bedrock, stream framing | Capture by path with platform recorded; replay against the first-party API with a model mapping (post-v1) | `F11.8` |

**Out of scope:** Managed Agents sessions, Message Batches (results are fetched later, not returned to the proxy), and the Admin API.

**What this corrects in the spec.** Two things the spec assumed do not hold for current Claude models: "temperature 0 where the user allows" (sampling parameters are rejected) and a judge that is forced to return JSON at temperature 0 (forced tool calls and sampling parameters are rejected; structured output replaces them). Determinism on these models comes from the judge being semantic, not from pinning the sampler.

**A standing caution.** Model rules change with every release. The capability and price tables each carry the date they were last checked, and the tasks that depend on model-specific behaviour say to confirm it against the documentation at build time.

### 20.1 As built

| Package | What it holds |
|---|---|
| `internal/cli/auth.go` | The credential order for replay and the judge: API key, auth token, `ant` CLI |
| `internal/capability` | What each Claude model accepts, dated; `Check` and `Adapt` |
| `internal/replay/prepare.go`, `internal/cli/preflight.go` | The pre-flight check: skip, adapt, or send; what was skipped and why is stored with the run |
| `internal/judge/precheck.go` | Refusal verdicts without a judge call; stop-reason changes |
| `internal/pricing` | The dated price table, cache rates, the long-prompt tier, fast mode |
| `internal/capture/filter.go`, `internal/replay/conversation.go` | Capture filters; conversation grouping and last turns |
| `internal/platform`, `internal/capture/platform.go` | Cloud platform URL shapes, the first-party request form, AWS event-stream decoding |

A case captured through a platform is stored as the Claude API request it stands for. The platform name is kept in the canonical view, so the golden store needed no migration. The run store is at schema version 3: a run records its compatibility settings, skipped cases and model mapping, so a resumed run and a later report see what the run sent.

Known limits:

- Nothing here has been tried against the live API or a live platform. The suite uses the fake provider.
- Thinking blocks in history are sent as stored. If redaction changed their text, the API may reject them.
- The capability table does not model API version `2026-10-21`, which rejects sampling parameters on every model.
- A SigV4-signed request cannot pass a proxy that forwards to another host. Bedrock is recorded with a bearer API key.
- Vertex AI streaming is assumed to be server-sent events.
- `llmtap stats` and replay cost estimates price Bedrock and Vertex cases at Anthropic's rates.

