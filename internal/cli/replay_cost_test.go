package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/solasamuel/llmtap/internal/exit"
	"github.com/solasamuel/llmtap/internal/pricing"
	"github.com/solasamuel/llmtap/internal/store"
)

func writeConfig(t *testing.T, yaml string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "llmtap.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// TC-095: a dry run says what would be replayed and what it would cost,
// and sends nothing (AC6.4.1). It needs no API key: nothing is called.
func TestDryRunSendsNothing(t *testing.T) {
	r := newReplayRig(t)
	r.env = map[string]string{}
	code, stdout, stderr := r.run("--dry-run", "--model", "claude-opus-5-5", "--temperature-zero")
	if code != exit.OK {
		t.Fatalf("exit %d\n%s\n%s", code, stdout, stderr)
	}
	r.nothingSent("dry run")
	if _, err := os.Stat(r.state); !os.IsNotExist(err) {
		t.Errorf("a dry run created the state directory (%v)", err)
	}
	// The seeded cases used 12+12+20+12 tokens in and 7+7+5+7 out; at $4
	// and $20 a million that is $0.000744.
	for _, want := range []string{
		"Dry run: nothing was sent",
		"4 cases",
		"56 input tokens", "26 output tokens",
		"$0.0007",
		pricing.AsOf,
		"Changed from the captured requests:",
		"temperature   (unset) → 0",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, stdout)
		}
	}
	// The judge is not estimated, and the output says so instead of
	// leaving it out.
	if !strings.Contains(strings.ToLower(stdout), "judg") {
		t.Errorf("stdout says nothing about judging:\n%s", stdout)
	}

	// Models without a price are named, and their cost is not shown as 0.
	_, stdout, _ = r.run("--dry-run", "--baseline")
	for _, want := range []string{"unknown", "claude-a", "claude-b", "gpt-a", "pricing:"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, stdout)
		}
	}
	if strings.Contains(stdout, "$0.0000") || strings.Contains(stdout, "$0\n") {
		t.Errorf("an unknown cost is shown as zero:\n%s", stdout)
	}
	// A dry run still refuses what a real run would refuse.
	if code, _, _ := r.run("--dry-run"); code != exit.Usage {
		t.Errorf("dry run with no override: exit %d", code)
	}
	if code, _, _ := r.run("--dry-run", "--baseline", "--filter", "tag=absent"); code != exit.Usage {
		t.Errorf("dry run with no cases: exit %d", code)
	}
}

// The cost of a run is in its summary and in the run store.
func TestReplayReportsCost(t *testing.T) {
	r := newReplayRig(t)
	code, stdout, stderr := r.run("--model", "claude-opus-5-5", "--filter", "provider=anthropic")
	if code != exit.OK {
		t.Fatalf("exit %d\n%s\n%s", code, stdout, stderr)
	}
	// The fake answers with 12 tokens in and 6 out: 3 × (12×$4 + 6×$20) / 1M.
	run, results := r.last()
	want := 3 * (12*4e-6 + 6*20e-6)
	if got := run.Totals.ReplayCostUSD; got < want-1e-9 || got > want+1e-9 || run.Totals.UnknownCost != 0 {
		t.Errorf("totals %+v, want a replay cost of %v", run.Totals, want)
	}
	for _, res := range results {
		if res.CostUSD == nil || *res.CostUSD <= 0 {
			t.Errorf("case %d has no cost", res.CaseID)
		}
	}
	if !strings.Contains(stdout, "cost: $0.0005") {
		t.Errorf("stdout:\n%s", stdout)
	}

	// No price: the summary says unknown, names the model and how to fix it.
	_, stdout, _ = r.run("--model", "m-next", "--ids", "1,2")
	for _, want := range []string{"cost: unknown", "m-next", "pricing:"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, stdout)
		}
	}
	if run, _ := r.last(); run.Totals.UnknownCost != 2 || run.Totals.ReplayCostUSD != 0 {
		t.Errorf("totals: %+v", run.Totals)
	}
}

// TC-098 at the command: a cost cap cannot be enforced on a model with no
// price, so replay refuses unless told the gap is accepted (AC6.4.3).
func TestMaxCostNeedsPricesOrConsent(t *testing.T) {
	r := newReplayRig(t)
	code, _, stderr := r.run("--model", "m-next", "--max-cost", "1")
	if code != exit.Usage || !strings.Contains(stderr, "--allow-unknown-cost") || !strings.Contains(stderr, "m-next") || !strings.Contains(stderr, "pricing:") {
		t.Errorf("exit %d\n%s", code, stderr)
	}
	// From the config file and the environment too.
	r.env["LLMTAP_REPLAY_MAX_COST_USD"] = "1"
	if code, _, _ := r.run("--baseline"); code != exit.Usage {
		t.Errorf("cap from the environment: exit %d", code)
	}
	r.nothingSent("cap without prices")
	delete(r.env, "LLMTAP_REPLAY_MAX_COST_USD")

	code, stdout, stderr := r.run("--model", "m-next", "--max-cost", "1", "--allow-unknown-cost")
	if code != exit.OK || !strings.Contains(stdout, "cost: unknown") {
		t.Errorf("with --allow-unknown-cost: exit %d\n%s\n%s", code, stdout, stderr)
	}
	// With a price for every model there is nothing to allow.
	if code, _, stderr := r.run("--model", "claude-sonnet-5-5", "--max-cost", "1"); code != exit.OK {
		t.Errorf("priced model: exit %d\n%s", code, stderr)
	}
	if code, _, _ := r.run("--baseline", "--max-cost", "-1"); code != exit.Usage {
		t.Errorf("negative cap: exit %d", code)
	}
}

// TC-096 at the command, with prices from the configuration: the run
// stops at the cap, is marked incomplete and exits 3 (AC6.4.2, AC6.4.3).
func TestMaxCostStopsTheRun(t *testing.T) {
	r := newReplayRig(t)
	// A dollar a token: every reply (12 in, 6 out) costs $18.
	cfg := writeConfig(t, "pricing:\n  m-next:\n    input: 1000000\n    output: 1000000\n")
	code, stdout, stderr := r.run("--config", cfg, "--model", "m-next", "--max-cost", "30", "--concurrency", "1")
	if code != exit.Runtime {
		t.Fatalf("exit %d, want 3\n%s\n%s", code, stdout, stderr)
	}
	if n := len(r.up.Requests()); n != 2 {
		t.Errorf("%d requests, want 2: the second reply crosses the cap", n)
	}
	run, results := r.last()
	if run.Status != store.RunIncomplete || len(results) != 2 || run.Totals.ReplayCostUSD != 36 {
		t.Errorf("run %s, %d results, totals %+v", run.Status, len(results), run.Totals)
	}
	for _, want := range []string{"incomplete (budget)", "2 replayed", "2 not attempted", "cost: $36.00"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, stdout)
		}
	}
	if !strings.Contains(stderr, "cost cap") || !strings.Contains(stderr, "$30.00") {
		t.Errorf("stderr:\n%s", stderr)
	}

	for name, yaml := range map[string]string{
		"negative price": "pricing:\n  m:\n    input: -1\n    output: 1\n",
		"negative cache": "pricing:\n  m:\n    input: 1\n    output: 1\n    cache_read: -0.5\n",
		"unknown field":  "pricing:\n  m:\n    input: 1\n    outptu: 1\n",
	} {
		if code, _, stderr := r.run("--config", writeConfig(t, yaml), "--baseline"); code != exit.Usage || !strings.Contains(stderr, "pricing") && !strings.Contains(stderr, "outptu") {
			t.Errorf("%s: exit %d\n%s", name, code, stderr)
		}
	}
}
