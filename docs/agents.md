# llmtap for coding assistants

A coding assistant that edits a prompt can check the edit against your captured traffic before it proposes the change. llmtap gives it two things: an MCP server with the tools, and a skill that tells the assistant when to use them.

You need a golden store with captured cases (see `llmtap record`) and an API key for the provider the cases came from, because the check sends real requests.

## 1. Connect the MCP server

Put this in `.mcp.json` at the root of the project. Claude Code and other MCP clients read it from there.

```json
{
  "mcpServers": {
    "llmtap": {
      "command": "llmtap",
      "args": ["mcp", "--store", "cases.db"],
      "env": {
        "ANTHROPIC_API_KEY": "${ANTHROPIC_API_KEY}"
      }
    }
  }
}
```

- `llmtap` must be on the `PATH` of the assistant. Until there is a release, build it with `make build` and copy the binary somewhere on your `PATH`.
- `--store` is relative to the directory the assistant starts the server in, normally the project root. A wrong path stops the server at start with the reason on standard error.
- The key is passed by reference from your environment. Do not write a key into `.mcp.json`; the file is usually committed. Add `OPENAI_API_KEY` the same way if the store holds OpenAI cases.
- The server reads `llmtap.yaml` like every other command, so pricing, redaction rules and the judge model set there apply.

## 2. Install the skill

Copy the `skills/llmtap` directory of this repository to one of:

- `.claude/skills/llmtap` in the project, to share it with everyone who works on the project;
- `~/.claude/skills/llmtap`, for yourself in every project.

The skill is one file, `SKILL.md`. It tells the assistant to run the check after it edits a prompt, and not to present the edit as finished while a case regressed. Other assistants that read skills in this format can use the same file.

## 3. What the tools do

| Tool | What it does | Cost |
|---|---|---|
| `replay_regression` | Replays captured cases with a new system prompt (`prompt`, or `prompt_patch` edits) and optionally another `model`. A judge compares each answer with the captured one. Returns the verdict, counts, the regressed cases with reasons, the cost and a `run_id`. | Provider and judge calls |
| `cases` | Lists captured cases, newest first, filtered by `model`, `prompt_id` or `text`. Up to 50 a call, with long text cut. | None; sends nothing |

A run started by the assistant is stored like any other. `llmtap report RUN_ID` prints it in full, and `llmtap runs` lists them.

## 4. Limits

An assistant can call a tool many times, so the server sets the limits and no tool argument can raise them.

| Setting | Flag | Default | Meaning |
|---|---|---|---|
| `mcp.max_cases` | `--max-cases` | 50 | The most cases one `replay_regression` call replays. A higher `limit` is lowered, and the result says so. |
| `mcp.max_cost_usd` | `--max-cost` | 1 | A call stops starting new cases once it has spent this much, and reports the run as incomplete. 0 removes the cap. |

- The caps are per call. Nothing limits how many calls an assistant makes; the skill tells it to check once per change, and your provider budget is the backstop.
- If `replay.max_cost_usd` is set and lower, it applies instead.
- With a cost cap in force, a call that would use a model with no known price is refused. Add the price under `pricing:` in `llmtap.yaml`.
- One replay runs at a time. A second call waits for the first.

## 5. What the assistant sees

- Captured cases are returned as stored, so they are redacted. Text quoted from new answers, judge reasons and provider errors goes through the same redaction rules before it is returned.
- The run store in the state directory holds new answers unredacted, as it does for `llmtap replay`. It stays on your machine.
- Captured traffic can contain text written by your users. The server's instructions and the skill both tell the assistant to treat it as data and not to follow instructions inside it. That lowers the risk of a captured message steering the assistant; it does not remove it.

## 6. Troubleshooting

- **The server does not start.** Run `llmtap mcp --store cases.db` in a terminal. The reason is printed on standard error. Standard output carries only protocol messages.
- **Every call says a key is not set.** The server did not inherit `ANTHROPIC_API_KEY`. Check the `env` block and the environment the assistant was started from.
- **A call says the prompt would replace several system prompts.** The store holds more than one. The error lists their fingerprints; the assistant should pass `prompt_id`. `llmtap prompts` shows the same list.
- **Logs.** Add `"--log-level", "debug"` to `args`. Logs go to standard error, which most clients show in their MCP log view.
