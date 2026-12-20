# Security and privacy

llmtap sits between your application and an LLM provider, so it sees API keys and whatever your users type. This page says what it stores, what it does to keep secrets and personal data out of what it stores, where that stops working, and how to report a problem.

llmtap is a local developer tool. It has no authentication of its own. Do not run it as a shared service.

## Reporting a vulnerability

Report it privately through GitHub: on the repository page, open **Security**, then **Report a vulnerability**. Please do not open a public issue for something that exposes keys or captured data.

Say what you did, what happened and which version (`llmtap version`). If a secret reached a store or a log, say which kind of secret and where it was in the request or response; do not send the secret itself.

There is no bug bounty. Fixes are released as a new version, and the changelog says what was fixed.

## What is stored, and where

| Where | What | Redacted | Meant to be committed |
|---|---|---|---|
| Golden store (`cases.db`, or the file given to `--store`) | Captured requests and responses, a few allowlisted headers, token counts, timings, tags | Yes, before anything is written | Yes, if you accept the limits below |
| `cases.jsonl` from `llmtap export` | The same cases as text | Yes | Yes |
| State directory (`.llmtap/`): `salt` | 32 random bytes that key the placeholders | Not applicable | **No** |
| State directory: `runs.db` | Replayed answers and judge verdicts | **No**: answers are kept as the provider sent them | **No** |
| Report files (`--report-json`, `--report-junit`, `--report-md`) and the terminal report | Verdicts, reasons, short excerpts | Yes: everything quoted goes through the redaction rules first | Yes |
| Logs (standard error) | Method, path, status, sizes, timings, counters | Bodies and header values are never logged | Yes |

The state directory is created with a `.gitignore` that ignores everything in it, so `git add .` does not pick it up. Do not upload it as a CI artifact.

API keys are read from the environment only (`ANTHROPIC_API_KEY`, `OPENAI_API_KEY`). A key in `llmtap.yaml` or on the command line is refused. During `record`, llmtap forwards the credentials your client sends and keeps none of them.

## What redaction does

Redaction runs in memory, before a case reaches the store.

- **Headers** are kept only if they are on a short allowlist (`content-type`, `anthropic-version`, `anthropic-beta`, plus what you add). Credential headers such as `authorization`, `x-api-key` and `cookie` cannot be added to it; the configuration is rejected.
- **Bodies** are scanned in every string, including strings nested as JSON inside tool calls. Built-in detectors cover provider API keys, bearer tokens, JWTs, AWS access keys, PEM private keys, email addresses and card numbers that pass the Luhn check.
- **Your own rules** add key names whose values are always replaced (`redact.keys`) and regular expressions (`redact.patterns`).
- **Credentials** become a plain placeholder such as `[REDACTED:api_key]`: nothing derived from the value is kept.
- **Identifying values** such as emails become a keyed placeholder such as `[REDACTED:email:3fa9c1ab]`. The suffix is a truncated HMAC under the salt, so one value reads the same everywhere and cannot be confirmed by guessing without the salt.
- **Fail closed.** After redacting, llmtap scans its own output again. If anything still matches, or if any step fails, the case is dropped and counted; it is not stored.

The store accepts only a type that the redaction package alone can construct, so no code path can write a case that skipped redaction. Tests plant marker secrets in every place traffic can carry them and check that none appears in any byte of the store, its journal files or the logs.

## What redaction cannot promise

Redaction is pattern-based. It finds what a pattern describes and nothing else.

- **Free-text personal data is not found.** A name, an address, a phone number, a diagnosis or an order history written in ordinary prose passes through unless one of your own rules matches it.
- **Secrets in an unfamiliar format are not found.** An internal token with no recognisable prefix looks like any other string.
- **The built-in list is short.** Phone numbers, national identity numbers, IBANs and postal addresses have no built-in detector. Add patterns for the ones your traffic carries.
- **Images and files are not inspected.** Base64 content in a request is stored as it is.
- **Old cases are not re-checked.** When you add a rule, cases captured before it keep what they had. `llmtap scan`, which will re-check an existing store, is not implemented yet; until it is, re-record or delete the affected cases.
- **The salt matters.** Anyone who has both a store and its salt can test guesses against keyed placeholders. Keep `.llmtap/salt` out of version control and out of artifacts.

Committing a store of real user traffic is your decision, and it should be made knowing the above. Read a sample of the cases first (`llmtap cases`, `llmtap cases show ID`). If in doubt, record against test accounts or synthetic conversations.

One effect on replay: a request is replayed with placeholders where the original values were. A prompt whose behaviour depends on the redacted value itself is not exercised faithfully.

## Threats and what is done about them

| Threat | What llmtap does | What remains |
|---|---|---|
| An API key is written to disk | Header allowlist with a hard deny list; body detectors; the typed store boundary; the self-check | A key in an unknown format inside body text |
| An API key appears in logs | Logs carry no bodies and no header values | Nothing known |
| Personal data in a committed store | Detectors, key rules and pattern rules | Free-text personal data that no rule describes |
| A placeholder is reversed | The salt is kept in the ignored state directory, never in the store | The salt leaking together with the store |
| Other machines use the proxy | It listens on `127.0.0.1` by default and warns when told to listen elsewhere | You bind it to a public interface |
| A request redirects the proxy to another host | The upstream is fixed at start-up; nothing in a request can change it | Nothing known |
| A model output manipulates the judge | The outputs are delimited and framed as data, the verdict is structured, and the judge's reasons are shown | A persuasive enough output can still sway a judge; read the reasons |
| An agent runs up cost through the MCP server | The server caps the cases and the cost of each call; no tool argument raises them | Many calls in a row. Your provider budget is the backstop |
| Text in a captured case steers an agent that reads it | The server and the skill tell the agent that captured text is data; replies are cut short and redacted | An agent can still be steered by what it reads |
| SQL injection through filters | Every filter value is a bound parameter | Nothing known |
| A vulnerable dependency | Five direct dependencies; `govulncheck` runs in CI | A vulnerability not yet published |
| Replayed answers leak | They stay in the ignored state directory; reports quote them only after redaction | You copy or upload `runs.db` |

## Replay and the judge send data out

`llmtap replay` sends the stored (redacted) requests to the provider again. With `--judge`, the request, the captured answer and the new answer are also sent to the judge model, which may be on another provider if you choose one with `--judge-model`. `llmtap mcp` does the same when an agent calls `replay_regression`. `llmtap record` sends nothing anywhere except to the upstream you configured.

## Supported versions

Only the latest release gets fixes.
