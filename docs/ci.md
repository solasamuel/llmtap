# llmtap in CI

A prompt or model change is replayed against the golden cases, judged, and the job fails if anything regressed.

## What the job needs

- The golden store (`cases.db`) in the repository or fetched as an artifact. It holds only redacted data.
- The provider API key for the cases, and for the judge if it is on another provider, as secrets.
- Nothing else. The state directory (`.llmtap/`) is created by the run and is not committed.

## GitHub Actions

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
            --prompt prompts/support.md --judge \
            --max-cost 2.00 \
            --report-junit llmtap.xml --report-md llmtap.md --report-json llmtap.json

      - name: Summary
        if: always()
        run: cat llmtap.md >> "$GITHUB_STEP_SUMMARY"

      - uses: actions/upload-artifact@v4
        if: always()
        with:
          name: llmtap-report
          path: |
            llmtap.xml
            llmtap.json
```

The report files are written whether the gate passes or not, so the later steps run with `if: always()`.

`go install ...@latest` works once the first release is tagged. Pin a version in place of `latest` so that a new llmtap release cannot change the result of your job. A prebuilt binary from the release page works as well and skips the Go set-up.

## Exit codes

| Exit | Meaning | What to do |
|---|---|---|
| 0 | No regression, no errors | Merge |
| 1 | A case regressed | Read the reasons in the summary |
| 2 | The command is wrong: a flag, the config, a missing key | Fix the job |
| 3 | The run could not finish: provider errors, judge errors, the cost cap, a timeout | Rerun, or continue with `llmtap replay --resume RUN_ID` |

A run with both regressions and errors exits 1.

## Choosing how strict to be

| Flag | Effect |
|---|---|
| `--max-regressions N` | Tolerate up to N regressed cases. Start from the judge's noise floor: see below. |
| `--min-score X` | Fail on any verdict scoring below X, however many regressions are tolerated. |
| `--max-errors N` | Tolerate up to N cases that could not be replayed or judged. |
| `--fail-on none` | Never exit 1. Regressions are still reported. Useful while a team learns what the judge says. |

**Measure the noise first.** A model does not answer the same way twice, and a judge sometimes calls that a regression. Run this once on your store:

```
llmtap replay --store cases.db --baseline --judge
```

It replays every case unchanged and prints the share the judge called regressed anyway. If that is 2% of 200 cases, a gate of `--max-regressions 0` will fail about four cases on a change that did nothing. Either tolerate that many, or use `--judge-votes 3`, which asks the judge three times per case and takes the majority, at three times the judge cost.

## Gating a run again

The gate can be applied to a stored run without replaying it:

```
llmtap report RUN_ID --store cases.db --max-regressions 2
```

This needs the run store from the replay step (`.llmtap/runs.db`), so keep the state directory between steps. The run store holds replies as the provider sent them, unredacted: do not upload it as an artifact. The report files are redacted and are safe to keep.

## What the JUnit file says

One test per case. A regressed case is a failure even when `--max-regressions` lets the job pass: the file reports what the judge found, and the exit code carries the policy. A case with no answer or no verdict is skipped, not passed.
