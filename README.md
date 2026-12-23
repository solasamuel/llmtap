# llmtap

**Regression tests for prompts, built from your real traffic.** llmtap records what your application actually sends to an LLM and what it gets back. When you change a prompt, a model or a parameter, it replays those requests with the change, has a judge model compare the new answers with the recorded ones, and fails your CI job if an answer got worse.

```
$ llmtap replay --store cases.db --prompt prompts/support-v2.md --judge
Run 20261220T220426Z-5730d0: complete
  8 cases: 8 replayed, 0 failed
  verdicts: 5 equivalent, 1 improved, 2 regressed, 0 judge errors

Regressed:
  case 4      score 0.15  The captured answer explains that the 30-day window has passed and offers store credit; the new answer gives neither.
  case 3      score 0.20  The captured answer offers a full refund under the 30-day policy; the new answer only says to contact support.

Gate: failed, exit 1: 2 of 8 judged cases regressed
```

It is one static binary. It is a local tool: nothing is sent anywhere except to the provider you already use.

## See it work in a minute

No API key needed. This runs the whole loop against a fake provider bundled with the repository:

```sh
git clone https://github.com/solasamuel/llmtap && cd llmtap
make demo
```

The demo records eight questions to a support bot, "tidies" the system prompt in a way that drops the refund rule, replays, and shows the two answers that broke. It needs Go 1.26 or later.

## Install

```sh
go install github.com/solasamuel/llmtap@latest
```

This works once the first release is tagged. Until then, build from a checkout with `make build`, which writes `./llmtap`. There is no cgo and nothing else to install.

## Quickstart

### 1. Record

Run llmtap between your application and the provider.

```sh
llmtap record --upstream https://api.anthropic.com --store cases.db
```

Then point your application at `http://127.0.0.1:7070`. With the Anthropic SDKs, set `ANTHROPIC_BASE_URL=http://127.0.0.1:7070`.

For OpenAI:

```sh
llmtap record --upstream https://api.openai.com --store cases.db
```

and set `OPENAI_BASE_URL=http://127.0.0.1:7070/v1`.

Your application keeps using its own API key; llmtap forwards it and does not store it. Responses, including streams, reach your application unchanged and unbuffered. Stop recording with Ctrl-C. Identical requests are stored once.

See what you have:

```sh
llmtap cases --store cases.db
llmtap cases show 3 --store cases.db
llmtap prompts --store cases.db
```

### 2. Replay a change

```sh
export ANTHROPIC_API_KEY=...        # replay calls the provider itself

llmtap replay --store cases.db --prompt prompts/support-v2.md --judge
```

Say what to change with any of:

| Flag | Change |
|---|---|
| `--prompt FILE` | Replace the system prompt |
| `--prompt-patch 'old=>new'` | Edit the system prompt in place |
| `--model NAME` | Replay on another model |
| `--param name=value` | Set a request parameter, for example `--param max_tokens=512` |

If the store holds more than one system prompt, `--prompt` asks you to choose one with `--prompt-id`; `llmtap prompts` lists them.

Replays cost money. Check first, and set a limit:

```sh
llmtap replay --store cases.db --prompt prompts/support-v2.md --judge --dry-run
llmtap replay --store cases.db --prompt prompts/support-v2.md --judge --max-cost 2.00
```

`--sample 50` replays a random 50 cases. A run that stops early (Ctrl-C, the cost limit, provider errors) keeps what it finished, and `llmtap replay --resume RUN_ID` continues it.

### 3. Read the result

The report is printed when the run ends. `llmtap report` prints the latest run again without sending anything; `llmtap report RUN_ID --verbose` quotes both answers for each regression; `llmtap runs` lists past runs.

| Exit | Meaning |
|---|---|
| 0 | No regression and no errors |
| 1 | A case regressed |
| 2 | The command is wrong: a flag, the configuration, a missing key |
| 3 | The run could not finish: provider or judge errors, the cost limit, an interrupt |

## Working with Claude

### Credentials

`llmtap record` forwards whatever your application sends (`x-api-key`, a bearer token, a workspace id) and stores none of it.

`llmtap replay` and the judge make their own calls and look for a credential in this order:

1. `ANTHROPIC_API_KEY`
2. `ANTHROPIC_AUTH_TOKEN`, sent as a bearer token
3. the profile you are signed in to with the `ant` CLI, if it is installed

With none of them, replay stops before sending anything. Sign in with `ant auth login`, or set `ANTHROPIC_API_KEY`.

A case is replayed with the `anthropic-version` and `anthropic-beta` headers it was captured with. `--anthropic-version` and `--anthropic-beta` replace them.

### Recording Claude Code or an Agent SDK application

```sh
llmtap record --upstream https://api.anthropic.com --store cases.db --capture-model 'claude-opus-*' --capture-rate 0.2
```

Then start the agent with `ANTHROPIC_BASE_URL=http://127.0.0.1:7070`. It works whether the agent uses an API key or is signed in.

An agent sends the whole conversation again at every step, so a session produces many cases that differ by one turn. `--capture-model` stores only the models you name and `--capture-rate` only a share of the requests; everything is still proxied. Afterwards:

```sh
llmtap cases --store cases.db --conversations
llmtap replay --store cases.db --model claude-sonnet-5-5 --last-turn --judge
```

`--conversations` groups the turns of each conversation, and `--last-turn` replays only the last turn of each.

### Replaying on another model

Models differ in what they accept. Before a replay with `--model` sends anything, llmtap checks each request against a built-in table of what each Claude model accepts and leaves out the cases the new model would reject, listing them by reason. They are not counted as failures.

```sh
llmtap replay --store cases.db --model claude-opus-5-5 --adapt --judge
```

`--adapt` rewrites what has an equivalent: sampling parameters are removed, a fixed thinking budget becomes adaptive thinking, and a forced tool choice becomes `auto`. Each rewrite is listed against its case. A request that ends with an assistant turn (a prefill) has no equivalent and stays skipped.

`--temperature-zero` is left out, with a warning, on models that reject `temperature`. Their answers vary from run to run, so run a baseline to see how much.

To describe a model llmtap does not know, or to correct the table:

```yaml
models:
  my-new-model:
    sampling: false
    thinking_budget: false
    forced_tool_choice: false
    prefill: false
```

### What the report tells you about Claude answers

- An answer that was given before and is now refused is a regression, with the refusal category, and no judge call is made. Refused both times is equivalent.
- An answer that now stops for another reason (cut off at the token limit, a paused turn) is listed, and the judge is told.
- Thinking is never shown to the judge and never appears in a report. Thinking blocks in a conversation's history are sent as stored.
- Regressions in cases that use tools Anthropic runs (web search, code execution) are listed apart: their results are live and can change with no change of yours.

### Bedrock, Vertex AI, Foundry and Claude Platform on AWS

Point `--upstream` at the platform's endpoint. Calls are stored as Claude API requests with the platform recorded. Bedrock's binary stream framing is decoded; a stream llmtap cannot decode is skipped, never stored in part.

A replay goes to the Claude API, not to the platform, and needs to be told which model a platform id means:

```sh
llmtap replay --store cases.db --baseline --model-map 'us.anthropic.claude-opus-5-5-v1:0=claude-opus-5-5'
```

Two limits. Requests signed with AWS SigV4 are signed for the host they are sent to, so they fail when sent through any proxy that forwards to another host, llmtap included: use a Bedrock API key (bearer token) while recording. And Bedrock and Vertex AI set their own prices, so llmtap reports the cost of traffic recorded there as unknown.

## In CI

```yaml
name: prompt regression
on:
  pull_request:
    paths: ["prompts/**"]

jobs:
  replay:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - uses: actions/setup-go@v5
        with:
          go-version: stable
      - run: go install github.com/solasamuel/llmtap@latest
      - name: Replay against the changed prompt
        env:
          ANTHROPIC_API_KEY: ${{ secrets.ANTHROPIC_API_KEY }}
        run: |
          llmtap replay --store cases.db \
            --prompt prompts/support.md --judge --max-cost 2.00 \
            --report-junit llmtap.xml --report-md llmtap.md
      - if: always()
        run: cat llmtap.md >> "$GITHUB_STEP_SUMMARY"
```

[docs/ci.md](docs/ci.md) covers how strict to make the gate (`--max-regressions`, `--min-score`, `--max-errors`, `--fail-on`) and how to gate a stored run again.

## The judge

A judge model reads the request, the recorded answer and the new answer, and returns `equivalent`, `improved` or `regressed` with a score and a one-line reason. Answers that are identical are not sent to it.

Three things to know before you trust it:

- **A judge favours its own output.** If the judge is the same model as the one under test, its verdicts lean towards "fine". llmtap picks a judge that is not the model under test, warns when you choose the same model yourself, and refuses with `--strict-judge`. Choose a judge with `--judge-model`.
- **A judge is noisy.** A model does not answer the same way twice, and a judge sometimes calls that a regression. Measure it on your own store with `llmtap replay --store cases.db --baseline --judge`, which replays everything unchanged and reports how much the judge flagged anyway. `--judge-votes 3` asks three times and takes the majority.
- **A judge can be wrong.** Every verdict comes with its reason so that you can check it. `llmtap judge-check` runs a judge over a small labelled set that ships with llmtap, as a sanity check on a judge you have not used before.

## What gets stored, and redaction

Before a case is written, llmtap removes credentials and personal data it can recognise:

- Headers are kept only from a short allowlist. `authorization`, `x-api-key` and cookies are never stored.
- Request and response bodies are scanned for provider API keys, bearer tokens, JWTs, AWS keys, private keys, email addresses and card numbers. Each is replaced with a placeholder such as `[REDACTED:api_key]` or `[REDACTED:email:3fa9c1ab]`.
- You add your own key names and patterns in `llmtap.yaml`.
- A case that cannot be redacted is dropped, not stored.

**This is pattern matching, and it has limits.** A customer's name or address in ordinary prose is not found. Read [SECURITY.md](SECURITY.md) before you commit a store of real user traffic.

llmtap keeps a state directory, `.llmtap/`, beside the store. It holds the redaction salt and the answers from replays, which are not redacted. It ignores itself in git. Do not commit it or upload it.

## Sharing cases with your team

`cases.db` is a SQLite file, which git cannot diff or merge. For review and merging there is a text form, one line per case:

```sh
llmtap export --store cases.db -o cases.jsonl
llmtap import --store cases.db cases.jsonl
```

The same cases always export to the same bytes, and everything is redacted again on import. [docs/fixtures.md](docs/fixtures.md) has the details.

## With a coding assistant

`llmtap mcp` is an MCP server. An assistant that edits a prompt can call it to check the edit against your recorded traffic before it proposes the change, within cost limits you set. [docs/agents.md](docs/agents.md) shows the setup; the skill is in [skills/llmtap](skills/llmtap/SKILL.md).

## Cost and latency

```sh
llmtap stats --store cases.db
llmtap stats --store cases.db --run RUN_ID
```

The first shows cases, tokens, cost and latency per model. The second sets the recorded figures beside the replayed ones for a run, which answers "what would this model change cost us?".

## Configuration

Flags override `LLMTAP_*` environment variables, which override `llmtap.yaml` in the working directory, which overrides the defaults. API keys are read from the environment only.

```yaml
upstream: https://api.anthropic.com
store: cases.db
redact:
  keys: [ssn, date_of_birth]
  patterns:
    - name: order-id
      regex: 'ORD-\d{8}'
replay:
  concurrency: 4
  max_cost_usd: 5
judge:
  model: anthropic:claude-sonnet-5-5
pricing:              # USD per million tokens, for models llmtap has no price for
  my-model:
    input: 2.5
    output: 10
```

`llmtap replay --print-config` prints the configuration in effect.

### Several upstreams behind one listener

`routes:` replaces `upstream:` when one llmtap sits in front of more than one server, such as a local model and a hosted API:

```yaml
routes:
  - name: local
    prefix: /local
    upstream: http://127.0.0.1:8080
    auth: none                # replay sends no credential
    strip_credentials: true   # a key sent here by mistake is not forwarded
  - name: anthropic
    prefix: /anthropic
    upstream: https://api.anthropic.com
    auth: env:ANTHROPIC_API_KEY
```

A local model served by llama-server (llama.cpp) is recorded through the OpenAI adapter. Its `timings` (prompt and output tokens with the time each took) are stored with the case and with each replayed answer, whether a stream carries them on its last content chunk or on a separate usage chunk; `llmtap cases show` prints them. `reasoning_content` is stored as thinking, which the judge is never shown. A case records the model the request asked for, not the file name llama-server answers with.

On a local server the model name in a request says little: a single-model llama-server ignores it, and one alias can stand for several files. A route marked `kind: llama-server` is asked what it is serving (`GET /props` and `GET /v1/models`) when `record` starts, and again when a reply shows another model or build. The asking is done by the capture worker, never while a client waits. Each case stores the identity it was captured under: served name, model file name, file size, parameter count, build and the SHA-256 of the chat template. The directory of the model file is never stored or logged. With `identity: {gguf_sha256: true}` on the route the model file is hashed too, once, and the hash is cached in the state directory.

```sh
llmtap served                                  # what each llama-server route serves now, and what the cases were captured under
llmtap replay --expect-served model-q8.gguf    # the change under test is the model behind the server
```

`--expect-served NAME|SHA256` is an override of its own: the requests are sent as captured, and replay first checks that the route is serving the named model (by served name, file name or file hash). It exits 2, sending nothing, if the server is serving something else or the very model the cases were captured under. Every run on a llama-server route records what it replayed against, and the report prints both identities. If the server starts serving another model during a run, the answer that showed it is not kept, no further case starts and the run is incomplete (exit 3); `--resume` continues it once the original model is back.

Replaying on a CPU is slow, free and one request at a time, and a route can say so:

```yaml
routes:
  - name: local
    prefix: /local
    upstream: http://127.0.0.1:8080
    kind: llama-server
    auth: none
    price: free        # every token costs exactly zero: shown as $0.00 (free route), never as unknown
    timeout: 30m       # per attempt on this route; a timeout is not retried
    concurrency: 1     # never more than the slots the server says it has
replay:
  max_duration: 8h     # or --max-duration, or LLMTAP_MAX_DURATION
  order: prefix        # the default when cases go to a llama-server
```

A free route's zero belongs to the route: the same model id on another route is priced from the table, or has no price. `--max-cost` needs no `--allow-unknown-cost` for free cases. Once a run has taken `--max-duration`, no new case starts and the requests in flight are abandoned; the run is incomplete (exit 3) and `--resume` carries on. `--dry-run` estimates how long a run will take from the timings stored for the served model: each case's prompt tokens over the median prefill rate plus its output tokens over the median decode rate; where no timings are stored it says so. In `prefix` order, cases are sent grouped by prompt fingerprint and then by request, so that consecutive requests share a prefix a single-slot server can keep in its prompt cache. The order is stored with the run and never changes which cases are replayed.

**Speed as a result.** On a CPU the question after "is the answer still right" is "how long did the prompt take". Where the server reported timings, `llmtap stats` adds a table with, for each model and served identity, the prefill and decode rates in tokens a second (the median, and the slowest 5% of calls as `P95`: 95% of the calls were at least that fast) and the share of prompt tokens the server took from its prompt cache. `llmtap stats --run RUN_ID` and the run report set the captured rates beside the replayed ones with their ratio, and the JSON report carries them in a `throughput` object (described in the report schema; the schema version is unchanged). Throughput is reported only: no exit code depends on it. Like everything in `stats`, it is read from stored figures, never from a request or a response.

**A judge on the same box.** `--judge-model route:NAME` (or `route:NAME/MODEL` where the server behind the route serves several) judges through a configured route, with the route's credential, or none when its `auth` is `none`. The judge is asked for the verdict through `response_format` with the verdict schema, which llama-server enforces by grammar; llmtap still checks the outcome and the score itself. On a route marked `price: free` its calls cost exactly zero. Three limits of a small machine are dealt with openly:

```yaml
judge:
  model: route:local
  budget_tokens: 3000   # scale the judge prompt down to fit a small context; 0: the usual budgets
  min_agreement: 12     # judge-check pairs out of 14 that --strict-judge requires
```

- *Memory.* A machine that holds one model at a time cannot replay under one and judge with another in the same run. `llmtap replay` without `--judge` stores the answers; load the judge, then `llmtap judge RUN_ID --judge-model route:local` judges the answers that have no verdict. It takes `--dry-run`, `--max-cost` and the gate flags, exits as `replay --judge` would, replays nothing, and can be run again after an interrupt or a cost cap. A run keeps one judge: a run already judged by another is refused.
- *Context.* The usual judge prompt can reach about 14,000 tokens. Before the first judge call the largest judge prompt of the run is compared with the context size the judge's llama-server reports, leaving room for the verdict; one that cannot fit is refused (exit 2) with both numbers, and nothing is sent. `judge.budget_tokens` scales the budgets of the prompt's sections down in proportion.
- *Quality.* A small model is a weak judge. `llmtap judge-check --judge-model route:local` records how many of the labelled pairs the judge agreed on, by judge and version of the judge prompt; for a judge on a route the judge is the route together with the model it is serving. A run with such a judge prints the last agreement recorded (`11/14`) or that it was never measured, and `--strict-judge` refuses a judge that was never measured, one below `judge.min_agreement`, and one that is the model under test.


**Nothing leaves the machine.** Some traffic must stay where it is. With `egress: local-only`, llmtap connects only to local addresses: loopback, private ranges (RFC 1918 and `fc00::/7`), and the ranges you list.

```yaml
egress: local-only            # or LLMTAP_EGRESS=local-only; the default is any
egress_allow: [100.64.0.0/10] # counted as local too, such as a tailnet
routes:
  - name: vault
    prefix: /vault
    upstream: http://127.0.0.1:8080
    auth: none
    private: true             # cases from this route stay on local hosts in every mode
```

- The check is made on the address being dialled, after the name has resolved, for every connection: the proxy, replay, the judge and the question a llama-server route is asked. An address that is not local is refused before a connection is opened. Proxy settings in the environment (`HTTPS_PROXY` and the like) are ignored in this mode, and the `ant` CLI is not asked for a credential.
- A route upstream, `--replay-upstream` or judge that is not local is a configuration error: `record` exits 2 at start-up, and `replay`, `judge` and `judge-check` exit 2 before sending anything. That includes the default Claude judge when `--judge` names none: name a judge on a local route with `--judge-model route:NAME`.
- A name that resolves to a local address when it is checked and to another one later is refused when it is dialled: the client gets a 502 during `record` (counted as `egress_refused` in the summary), and during a replay the case fails with the error kind `egress_refused`. The log line gives the route and the host and nothing of the request.
- A route marked `private: true` marks its cases `egress=local` (`llmtap cases --json` shows it). Whatever `egress` is set to, such a case is never replayed against, or judged by, a host that is not local: the command exits 2 before any request and says how many cases are affected. The marker comes from the configuration, never from a request, and `export` and `import` keep it.

**Several agents behind one llmtap.** When more than one agent sends traffic through the same llmtap, each can say which it is:

```yaml
control_headers:
  agent: x-llmtap-agent   # the request header that carries the label; empty, the default, turns it off
  forward: false          # true: send the header on to the upstream
routes:
  - name: vault
    prefix: /vault
    upstream: http://127.0.0.1:8080
    agent: vault          # the label of this route's requests that carry no header
```

```sh
llmtap agents                                  # each agent: cases, models, prompt fingerprints
llmtap cases --filter agent=planner            # also on prompts, stats, export and replay
llmtap replay --filter agent=planner --prompt planner-v2.md --judge
```

- A request's agent is the header's value when that is a label (at most 64 letters, digits, `.`, `_` and `-`), otherwise its route's `agent`, otherwise nothing. A header that is not a label, or that the redaction rules match, leaves the case without an agent; the value is stored nowhere, and the summary `record` prints counts such requests.
- The header is llmtap's, not the model's: it is removed before the request is forwarded unless `forward` is set, and it is never among the headers stored with a case. A header name that could carry a credential (`x-agent-token`, `authorization`) is refused when the configuration is read.
- The same request from two agents is two cases. A case without an agent is identified exactly as before, so stores and fixture files made by earlier versions are unchanged.
- A label is a convenience for finding cases, not an identity: any client can send any label.

[docs/local-regression.md](docs/local-regression.md) puts the pieces of this section together: a week of a private assistant's traffic as the regression suite for a model swap and for a change to one agent's prompt, all on one machine. `make demo-local` runs it offline against a fake llama-server.

[docs/pi.md](docs/pi.md) is the whole set-up for Pi: a `models.json` whose providers point at llmtap routes, with each hat's label set from an environment variable.

A change to one agent's prompt or skill is judged on that agent's traffic: `--filter agent=planner` selects the cases, so the check that a new prompt replaces only one captured prompt, and the gate, see the planner's cases alone, even when another agent uses the same system prompt. `llmtap stats --by agent` prints the per-model table once for each agent, with throughput where its cases carry timings. A run over the cases of several agents lists its verdict counts for each under `by agent` in the report, in the Markdown summary and as `agents` in the JSON report. Turns of one conversation are never joined across agents or routes, and `--last-turn` works within the filter. The MCP tools `cases` and `replay_regression` take an `agent` argument.

A request to `/local/v1/chat/completions` goes to the first server as `/v1/chat/completions`. Only the path chooses the route: the table is read at start-up, no header can change it, and a path that matches no route gets a 404 and is forwarded nowhere. Each case records its route (`llmtap cases show` prints it), and `llmtap replay` sends it back there with that route's credential: none, the named environment variable, or, with no `auth`, whatever the provider's own rules find. `--route NAME` sends every selected case through one route instead, which is also what a case needs when its route is no longer configured.

## Limitations

- **Tools are not run again.** A recorded conversation that contains tool results is replayed with those results. A change that would make the model call a different tool is judged on the call it makes, not on what the tool would have returned.
- **Redacted values are replayed as placeholders.** A prompt whose behaviour depends on a redacted value is not exercised faithfully.
- **Redaction does not find free-text personal data**, and `llmtap scan`, which will re-check a store against new rules, is not implemented yet.
- **The judge is a model.** It is biased towards its own output, noisy and sometimes wrong. See above.
- **Token counts a response does not carry are unknown, not zero.** A Chat Completions stream reports usage only when the request sets `stream_options.include_usage`. Without it the case shows `unknown` for tokens and cost, and a cost limit treats it like a model with no price. Cases stored before this was so keep the zeros they were stored with.
- **Requests that continue a server-held thread are not stored**: they hold only part of the conversation. Cases that point at an uploaded file or a container replay only while it exists.
- **Only the Anthropic Messages API and the OpenAI Chat Completions API are recorded.** Other endpoints pass through the proxy and are not stored.
- **Built-in prices cover Claude models on Anthropic's API only**, as published on the date `llmtap replay --dry-run` prints; llmtap warns when that is more than 90 days ago. Add others under `pricing:`. Without a price, a cost limit cannot be enforced and the run is refused unless you pass `--allow-unknown-cost`.
- **One machine, one user.** The proxy has no authentication. It listens on `127.0.0.1` by default; do not expose it.
- **Not yet verified against live providers in this repository's tests.** The test suite runs against a fake provider.

## Development

```sh
make build     # static binary
make test      # vet and tests with the race detector
make cover     # tests with the coverage thresholds
make lint      # golangci-lint
make vuln      # govulncheck
make demo      # the offline demo
```

The design is in [docs/architecture.md](docs/architecture.md). Changes are in [CHANGELOG.md](CHANGELOG.md).
