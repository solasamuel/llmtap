# A regression suite for a private assistant, on the same box

This is a walk-through for one situation: an assistant with several hats (agents) runs against a model served by llama-server on the machine it lives on, some of what it handles must never leave that machine, and you want to know whether a different model file, or a change to one hat's prompt or skill, makes its answers worse on the requests it really gets.

The steps: capture a week of real use, measure how noisy the judge is, check a model swap, gate a prompt change for one hat.

`make demo-local` runs every command below, as written, in under a minute against a fake llama-server: no model, no network, no API key. Run it first to see the output of each step.

## The configuration

`llmtap.yaml`, in the directory you run llmtap from:

```yaml
listen: 127.0.0.1:7070
store: cases.db
egress: local-only             # nothing here may leave the machine
control_headers:
  agent: x-llmtap-agent
routes:
  - name: local
    prefix: /local
    upstream: http://127.0.0.1:8080
    kind: llama-server
    auth: none
    strip_credentials: true
    price: free
    timeout: 30m
    concurrency: 1
  - name: vault
    prefix: /vault
    upstream: http://127.0.0.1:8080
    kind: llama-server
    auth: none
    strip_credentials: true
    private: true              # the vault's cases stay on local hosts
    agent: vault
    price: free
    timeout: 30m
    concurrency: 1
judge:
  model: route:local
```

- `egress: local-only` makes llmtap refuse any connection to an address that is not loopback or private, for the proxy, replay and the judge alike. Leave it out if some hats use a hosted model through another route.
- The `vault` route leads to the same server and is marked `private: true`: its cases are marked `egress=local` and are never replayed against, or judged by, a host that is not local, whatever the mode and whatever flags a later command is given.
- `kind: llama-server` lets llmtap ask the server which model file it is serving, and store that with each case.
- `price: free`, a long `timeout` and `concurrency: 1` describe a CPU: nothing is billed, a request can take minutes, and the server works on one at a time.
- `judge.model: route:local` makes the model on the same server the judge. No judge call leaves the machine.

Point each hat at `http://127.0.0.1:7070/local/v1` (the vault hat at `/vault/v1`) and have it send its name in the `x-llmtap-agent` header. For Pi, [pi.md](pi.md) has the exact files.

## 1. Capture a week

```sh
llmtap record --tag week-52
```

Leave it running while the assistant is used. Every exchange is stored as a case, with the tag, the route it came through, the hat that sent it and the model file that answered. Stop it with Ctrl-C; it prints how many cases it captured. Give each week its own tag (`--tag week-53`), so that a suite is a week you can name.

```sh
llmtap agents
```

lists each hat with its cases, models and prompt fingerprints. `llmtap cases show ID` shows `egress local` on a case from the vault route.

## 2. Measure the noise floor

Before changing anything, replay a sample unchanged and have the judge compare each new answer with the captured one:

```sh
llmtap replay --baseline --judge --filter tag=week-52 --sample 30
```

Nothing was changed, so every "regressed" in this run is noise: the model answering differently twice, or the judge being wrong. The report gives it as a percentage. A later run means something only where it is clearly above this number.

A small local model is a weak judge. Measure it once, and again whenever the judge model or llmtap's judge prompt changes:

```sh
llmtap judge-check --judge-model route:local
```

It prints how many of the labelled pairs the judge agreed on, and llmtap remembers the result: every later report says what this judge scored, or that it was never measured. If the judge agrees on fewer pairs than `judge.min_agreement` (12 of 14 by default), do not gate on its verdicts: read the regressions it reports with `--verbose` and decide yourself. `--strict-judge` refuses to run with a judge that was never measured or scored below the bar.

On a CPU the 30 cases take a while: the report says how long, and how fast the server read prompts and wrote answers.

## 3. Check a model swap

Restart llama-server with the other file (here the Q8_0 quantisation in place of Q4_K_M), then:

```sh
llmtap served
```

shows what each route is serving now, and what the cases were captured under. Then replay the week against it:

```sh
llmtap replay --expect-served qwen3.5-4b-Q8_0.gguf --route local --filter tag=week-52 --max-duration 8h
```

- `--expect-served` names the change under test: the requests are sent exactly as captured, and the run starts only if the server is serving that file (a served name or the file's SHA-256 works too) and the cases were captured under something else. If the old file is still loaded, it stops before sending anything.
- `--route local` sends every case through one route. `--expect-served` checks one server, and the week's cases came through two routes (`local` and `vault`). Both lead to the same llama-server here, so nothing changes about where the vault's cases go: they stay on this machine, which is all `private` requires.
- `--max-duration 8h` is for the night: when the time is up no new case starts, and `llmtap replay --resume RUN_ID` carries on the next evening.

This run has no `--judge`: a machine that holds one model at a time cannot answer with one and judge with another. The answers are stored. Judge them as a second step, after loading the judge model if it is a different one:

```sh
llmtap judge RUN_ID
```

It judges the stored answers that have no verdict yet, under the same gate and exit codes as `replay --judge`: exit 0 when nothing regressed, 1 when something did. It can be interrupted and run again.

When the judge is the model whose answers it is judging, the report says so. A model tends to favour its own output; where you can, judge with the model you trust more, which is usually the one you are moving from.

```sh
llmtap stats --run RUN_ID
```

sets the speed of the captured calls beside the replayed ones: prompt tokens read a second, and tokens written a second. A larger quantisation reads about twice the bytes per token, so on a machine limited by memory bandwidth expect it to be slower, whatever the judge says about its answers. Speed is reported and never gated: the decision is yours.

## 4. Gate a change to one hat

To change one hat's prompt (or a skill that ends up in it), put the new text in a file and replay that hat's cases with it:

```sh
llmtap replay --filter agent=planner --prompt prompts/planner-v2.md --judge --verbose
```

Only the planner's cases are replayed and judged, even if another hat uses the same system prompt. The exit status is 1 when a case regressed, and `--verbose` quotes the captured answer and the new one under each. In the demo the new prompt has lost the line "Never move a fixed appointment", and the one case that depended on it catches that.

## What this does and does not tell you

- It answers: on the requests this assistant really got, does the new model or prompt give answers that the judge accepts as no worse, and how long did it take.
- It does not promise identical output, and a verdict is only as good as the judge's measured agreement.
- Tools are not run again. A captured request carries the tool results it had, and the model's next step is what is compared.
- Names in `llmtap.yaml` should be addresses for private routes (`127.0.0.1`), not host names: a host name is looked up before the address can be checked.
- llmtap only sees what goes through it. llama-server, or the assistant itself, can make connections of their own.

## On the real machine

Times here depend on the machine, the model and the length of the prompts, and this document has not yet been checked against a run on the target machine. When you follow it there for the first time, note beside each step how long it took and anything that had to be done differently.
