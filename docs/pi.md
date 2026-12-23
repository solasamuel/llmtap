# Pi through llmtap

[Pi](https://pi.dev) reads its providers from `~/.pi/agent/models.json`. Each provider has a base URL, an API type and optional headers, and a header value can come from an environment variable. Pointing every provider's base URL at an llmtap route is the whole integration: Pi is not patched, and nothing in Pi knows llmtap is there.

What you get: every model call of every hat is stored as a case, labelled with the route it went through and the hat that sent it, ready to be replayed when a prompt, a skill or the model changes.

## 1. llmtap.yaml

```yaml
listen: 127.0.0.1:7070
store: cases.db
control_headers:
  agent: x-llmtap-agent        # the header each hat labels its requests with
routes:
  - name: local                # llama-server on this machine
    prefix: /local
    upstream: http://127.0.0.1:8080
    kind: llama-server         # ask the server what it is serving
    auth: none                 # replay sends no credential
    strip_credentials: true    # a key sent here by mistake is not forwarded
    price: free
  - name: anthropic
    prefix: /anthropic
    upstream: https://api.anthropic.com
    auth: env:ANTHROPIC_API_KEY
```

The agent header is removed before a request is forwarded, so neither llama-server nor the Claude API sees it.

## 2. ~/.pi/agent/models.json

```json
{
  "providers": {
    "local": {
      "baseUrl": "http://127.0.0.1:7070/local/v1",
      "api": "openai-completions",
      "apiKey": "none",
      "headers": { "x-llmtap-agent": "$JALINGO_HAT" },
      "models": [
        {
          "id": "qwen3.5-4b",
          "contextWindow": 4096,
          "cost": { "input": 0, "output": 0, "cacheRead": 0, "cacheWrite": 0 }
        }
      ]
    },
    "anthropic": {
      "baseUrl": "http://127.0.0.1:7070/anthropic",
      "api": "anthropic-messages",
      "headers": { "x-llmtap-agent": "$JALINGO_HAT" }
    }
  }
}
```

- `local` is a new provider: Pi sends Chat Completions requests to `/local/v1/chat/completions`, which llmtap forwards to llama-server as `/v1/chat/completions`.
- `anthropic` changes Pi's built-in provider: its Messages requests go to `/anthropic/v1/messages`, and on to `https://api.anthropic.com/v1/messages`. Pi finds the Claude credential as it always does; llmtap forwards it and never stores it.
- `"$JALINGO_HAT"` is read from the environment of the Pi process when it sends a request. Use any variable name; the value is the hat's label: at most 64 letters, digits, `.`, `_` and `-`. If a hat is started without the variable and its requests carry an empty header, llmtap counts each as an invalid label and stores the case without an agent.

## 3. Record

```sh
llmtap record --config llmtap.yaml
```

Then start each hat with its label:

```sh
JALINGO_HAT=planner pi
JALINGO_HAT=scribe pi
```

`llmtap record` prints a summary when it stops (Ctrl-C): how many cases were captured, and how many requests carried a label that was refused.

## 4. Look at what was captured

```sh
llmtap agents --store cases.db                           # each hat: cases, models, prompt fingerprints
llmtap cases --store cases.db --filter agent=planner     # one hat's cases
llmtap cases --store cases.db --conversations            # turns of one session, grouped
llmtap stats --store cases.db --by agent                 # tokens, latency and throughput per hat
```

An agent session is one growing conversation: every request repeats the one before and adds a turn. `llmtap replay --last-turn` replays only the last turn of each, which exercises everything the earlier ones did.

## Things to know

- **Usage on streams.** Pi asks for `stream_options.include_usage` by default, so a streamed case has its token counts. A provider configured with `compat.supportsUsageInStreaming: false` does not; llama-server's `timings` still give the counts for such a case.
- **Tools are not run again.** A replay sends the captured request, tool results included, and compares the model's next step. Nothing is read, written or executed on replay.
- **Private hats.** Give a hat that handles private notes its own route marked `private: true` (see the README, "Nothing leaves the machine"), and point that hat's Pi at the route's prefix. Its cases are then never replayed against, or judged by, a hosted model.
- **Not verified against a live Pi.** The base URL forms above follow how the OpenAI and Anthropic SDKs that Pi uses build their request paths (`baseUrl` + `/chat/completions`, and `baseUrl` + `/v1/messages`). If your Pi version sends another path, it shows quickly: a request whose path matches no route gets a 404 from llmtap, is forwarded nowhere, and is counted as `no_route` in the summary `record` prints; a path that reaches the upstream but is not a generation endpoint is counted as `endpoint`.
- **The request shapes llmtap is tested against** are pinned as fixtures (`internal/adapter/openai/testdata/wire/pi_*` and `internal/adapter/anthropic/testdata/wire/pi_*`). They were written from Pi's source, not recorded; see the README beside them.
