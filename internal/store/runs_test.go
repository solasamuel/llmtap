package store

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/solasamuel/llmtap/internal/model"
)

func newRuns(t testing.TB) *Runs {
	t.Helper()
	r, err := OpenRuns(ctx, filepath.Join(t.TempDir(), "runs.db"), ReadWrite)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r
}

func ptr[T any](v T) *T { return &v }

func sampleRun() Run {
	return Run{
		Override: model.Override{
			Prompt:      ptr("You are terse."),
			PromptPatch: []model.Patch{{Find: "careful", Replace: "careless"}},
			Model:       ptr("claude-next"),
			Params:      map[string]any{"temperature": 0.2, "top_k": nil, "stop": []any{"END"}},
		},
		CaseIDs:         []int64{1, 3, 8},
		Filter:          Filter{Provider: "anthropic", PromptFP: "3fa9c1ab12cd", Tag: "smoke", Text: "parcel", IDs: []int64{3, 1}, Limit: 20, Since: t0},
		JudgeModel:      "claude-judge-1",
		JudgePromptHash: "9d02e7c4aa10",
		Version:         "v0.1.0-test",
	}
}

// TC-081: a run records its override, filter, judge model, judge prompt
// hash, llmtap version and totals (AC5.5.3).
func TestRunMetadataIsRecorded(t *testing.T) {
	r := newRuns(t)
	before := time.Now().Add(-time.Second)
	run, err := r.CreateRun(ctx, sampleRun())
	if err != nil {
		t.Fatal(err)
	}
	if run.ID == "" || run.Status != RunRunning || run.StartedAt.Before(before) || !run.FinishedAt.IsZero() {
		t.Fatalf("created run: %+v", run)
	}
	got, err := r.Run(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if g, w := mustJSON(t, got), mustJSON(t, run); g != w {
		t.Errorf("the run changed in the store:\n got %s\nwant %s", g, w)
	}
	// Spelled out, so the comparison above cannot pass on two empty runs.
	want := sampleRun()
	if *got.Override.Prompt != "You are terse." || *got.Override.Model != "claude-next" || len(got.Override.PromptPatch) != 1 ||
		got.Override.PromptPatch[0] != want.Override.PromptPatch[0] {
		t.Errorf("override: %s", mustJSON(t, got.Override))
	}
	if v, ok := got.Override.Params["top_k"]; !ok || v != nil {
		t.Errorf("a parameter the override deletes (nil) did not survive: %v", got.Override.Params)
	}
	if got.Override.Params["temperature"] != 0.2 {
		t.Errorf("params: %v", got.Override.Params)
	}
	if got.Filter.Provider != "anthropic" || got.Filter.PromptFP != "3fa9c1ab12cd" || got.Filter.Tag != "smoke" || got.Filter.Text != "parcel" ||
		!slices.Equal(got.Filter.IDs, []int64{3, 1}) || got.Filter.Limit != 20 || !got.Filter.Since.Equal(t0) {
		t.Errorf("filter: %+v", got.Filter)
	}
	if !slices.Equal(got.CaseIDs, []int64{1, 3, 8}) {
		t.Errorf("case ids: %v", got.CaseIDs)
	}
	if got.JudgeModel != "claude-judge-1" || got.JudgePromptHash != "9d02e7c4aa10" || got.Version != "v0.1.0-test" {
		t.Errorf("judge and version: %+v", got)
	}

	totals := Totals{Cases: 30, Replayed: 29, ReplayErrors: 1, Equivalent: 20, Improved: 4, Regressed: 5, JudgeErrors: 0, ReplayCostUSD: 0.41, JudgeCostUSD: 0.07}
	if err := r.FinishRun(ctx, run.ID, RunComplete, totals); err != nil {
		t.Fatal(err)
	}
	got, err = r.Run(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != RunComplete || got.Totals != totals || got.FinishedAt.Before(got.StartedAt) {
		t.Errorf("finished run: %+v", got)
	}

	if _, err := r.Run(ctx, "no-such-run"); !errors.Is(err, ErrNotFound) {
		t.Errorf("a missing run: %v", err)
	}
	if err := r.FinishRun(ctx, "no-such-run", RunComplete, Totals{}); !errors.Is(err, ErrNotFound) {
		t.Errorf("finishing a missing run: %v", err)
	}
	for _, bad := range []string{RunRunning, "", "done"} {
		if err := r.FinishRun(ctx, run.ID, bad, Totals{}); err == nil {
			t.Errorf("a run was finished with status %q", bad)
		}
	}
}

func TestRunsAreListedNewestFirst(t *testing.T) {
	r := newRuns(t)
	var created []string
	for i := range 30 {
		run := sampleRun()
		run.StartedAt = t0.Add(time.Duration(i/3) * time.Second) // three runs start in each second
		got, err := r.CreateRun(ctx, run)
		if err != nil {
			t.Fatal(err)
		}
		created = append(created, got.ID)
	}
	if n := len(slices.Compact(slices.Sorted(slices.Values(created)))); n != 30 {
		t.Fatalf("%d distinct ids for 30 runs", n)
	}
	all, err := r.Runs(ctx, 0)
	if err != nil || len(all) != 30 {
		t.Fatalf("%d runs, %v", len(all), err)
	}
	for i := 1; i < len(all); i++ {
		if all[i].StartedAt.After(all[i-1].StartedAt) {
			t.Fatalf("runs are not newest first at %d", i)
		}
	}
	// Ids sort by start time, so a listing by name is a listing by time.
	if !strings.HasPrefix(all[0].ID, "20261201T093009Z-") {
		t.Errorf("id %q does not start with its start time", all[0].ID)
	}
	few, err := r.Runs(ctx, 5)
	if err != nil || len(few) != 5 || few[0].ID != all[0].ID {
		t.Errorf("limit 5: %d runs, %v", len(few), err)
	}
	// A run that names its own id keeps it; the same id twice is refused.
	named := sampleRun()
	named.ID = "nightly-1"
	if got, err := r.CreateRun(ctx, named); err != nil || got.ID != "nightly-1" {
		t.Errorf("%+v, %v", got, err)
	}
	if _, err := r.CreateRun(ctx, named); err == nil {
		t.Error("two runs share an id")
	}
}

func sampleResult(runID string, caseID int64) Result {
	return Result{
		RunID: runID, CaseID: caseID, Status: ResultOK,
		Response:  json.RawMessage(`{"type":"message","content":[{"type":"text","text":"On its way."}],"temperature":0.10}`),
		LatencyMs: 912, Usage: model.Usage{InputTokens: 12, OutputTokens: 7, CacheReadTokens: 3, CacheWriteTokens: 2}, CostUSD: ptr(0.0031),
	}
}

func TestResultsAndVerdicts(t *testing.T) {
	r := newRuns(t)
	run, err := r.CreateRun(ctx, sampleRun())
	if err != nil {
		t.Fatal(err)
	}
	ok := sampleResult(run.ID, 2)
	failed := Result{RunID: run.ID, CaseID: 1, Status: ResultReplayError, ErrorKind: "server_error", Error: "upstream returned 529"}
	for _, res := range []Result{ok, failed} {
		if err := r.SaveResult(ctx, res); err != nil {
			t.Fatal(err)
		}
	}
	results, err := r.Results(ctx, run.ID)
	if err != nil || len(results) != 2 {
		t.Fatalf("%d results, %v", len(results), err)
	}
	// Ordered by case id.
	if g, w := mustJSON(t, results), mustJSON(t, []Result{failed, ok}); g != w {
		t.Errorf("results:\n got %s\nwant %s", g, w)
	}
	if string(results[1].Response) != string(ok.Response) {
		t.Errorf("the response did not come back byte for byte: %s", results[1].Response)
	}
	if results[0].CostUSD != nil || results[0].Response != nil {
		t.Errorf("a failed replay has a cost or a response: %+v", results[0])
	}
	// Replaying a case again within a run replaces its result.
	again := ok
	again.LatencyMs = 5
	if err := r.SaveResult(ctx, again); err != nil {
		t.Fatal(err)
	}
	if results, _ = r.Results(ctx, run.ID); len(results) != 2 || results[1].LatencyMs != 5 {
		t.Errorf("results after a retry: %+v", results)
	}

	verdicts := []Verdict{
		{RunID: run.ID, CaseID: 1, Status: VerdictJudgeError, Reason: "the judge returned no JSON", Raw: "I think they are similar"},
		{RunID: run.ID, CaseID: 2, Status: VerdictOK, Outcome: "regressed", Score: 0.25, Reason: "Drops the delivery date.", Source: SourceJudge,
			Inconsistent: true, JudgeCostUSD: ptr(0.0009), Raw: `{"outcome":"regressed"}`},
		{RunID: run.ID, CaseID: 3, Status: VerdictOK, Outcome: "equivalent", Score: 1, Source: SourceIdentical},
	}
	for _, v := range slices.Backward(verdicts) {
		if err := r.SaveVerdict(ctx, v); err != nil {
			t.Fatal(err)
		}
	}
	got, err := r.Verdicts(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if g, w := mustJSON(t, got), mustJSON(t, verdicts); g != w {
		t.Errorf("verdicts:\n got %s\nwant %s", g, w)
	}

	// What does not belong to a run, or is not a known status, is refused.
	for name, err := range map[string]error{
		"result for a missing run":  r.SaveResult(ctx, sampleResult("no-such-run", 1)),
		"verdict for a missing run": r.SaveVerdict(ctx, Verdict{RunID: "no-such-run", CaseID: 1, Status: VerdictOK, Outcome: "equivalent", Source: SourceJudge}),
		"result status":             r.SaveResult(ctx, Result{RunID: run.ID, CaseID: 9, Status: "fine"}),
		"verdict status":            r.SaveVerdict(ctx, Verdict{RunID: run.ID, CaseID: 9, Status: "fine"}),
		"verdict outcome":           r.SaveVerdict(ctx, Verdict{RunID: run.ID, CaseID: 9, Status: VerdictOK, Outcome: "better", Source: SourceJudge}),
		"verdict source":            r.SaveVerdict(ctx, Verdict{RunID: run.ID, CaseID: 9, Status: VerdictOK, Outcome: "improved", Source: "vibes"}),
		"result that is not JSON":   r.SaveResult(ctx, Result{RunID: run.ID, CaseID: 9, Status: ResultOK, Response: json.RawMessage(`{"cut off`)}),
	} {
		if err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if results, _ = r.Results(ctx, run.ID); len(results) != 2 {
		t.Errorf("%d results after the refused writes", len(results))
	}
	// Another run's rows stay out of this one's.
	other, _ := r.CreateRun(ctx, sampleRun())
	if res, err := r.Results(ctx, other.ID); err != nil || len(res) != 0 {
		t.Errorf("a new run has %d results, %v", len(res), err)
	}
}

// AC5.5.2: a result is on disk as soon as SaveResult returns. A second
// handle sees it with nothing closed or flushed in between.
func TestResultsAreWrittenAsTheyComplete(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runs.db")
	w, err := OpenRuns(ctx, path, ReadWrite)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Close() }()
	run, err := w.CreateRun(ctx, sampleRun())
	if err != nil {
		t.Fatal(err)
	}
	reader, err := OpenRuns(ctx, path, ReadOnly)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close() }()
	for i := int64(1); i <= 5; i++ {
		if err := w.SaveResult(ctx, sampleResult(run.ID, i)); err != nil {
			t.Fatal(err)
		}
		if res, err := reader.Results(ctx, run.ID); err != nil || len(res) != int(i) {
			t.Fatalf("after %d results the reader sees %d, %v", i, len(res), err)
		}
	}
	if got, err := reader.Run(ctx, run.ID); err != nil || got.Status != RunRunning {
		t.Errorf("%+v, %v", got, err)
	}
	if err := reader.SaveResult(ctx, sampleResult(run.ID, 9)); err == nil {
		t.Error("a read-only run store accepted a result")
	}
}

const killHelperEnv = "LLMTAP_STORE_KILL_HELPER"

// TestKillHelper is not a test: TestCompletedResultsSurviveAKill runs it
// in a child process, which writes results until it is killed.
func TestKillHelper(t *testing.T) {
	path := os.Getenv(killHelperEnv)
	if path == "" {
		t.Skip("helper process for TestCompletedResultsSurviveAKill")
	}
	r, err := OpenRuns(ctx, path, ReadWrite)
	if err != nil {
		t.Fatal(err)
	}
	run := sampleRun()
	run.ID = "killed"
	if _, err := r.CreateRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	for i := int64(1); ; i++ {
		if err := r.SaveResult(ctx, sampleResult("killed", i)); err != nil {
			t.Fatal(err)
		}
		fmt.Printf("saved %d\n", i) // only after SaveResult has returned
		if i >= 10 {
			time.Sleep(2 * time.Millisecond) // keep working until killed, never Close
		}
	}
}

// TC-080, at the level of the store: a process killed outright loses no
// result whose write had returned (AC5.5.2).
func TestCompletedResultsSurviveAKill(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a child process")
	}
	path := filepath.Join(t.TempDir(), "runs.db")
	cmd := exec.Command(os.Args[0], "-test.run=^TestKillHelper$", "-test.count=1")
	cmd.Env = append(os.Environ(), killHelperEnv+"="+path)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	confirmed := int64(0)
	lines := bufio.NewScanner(out)
	for confirmed < 12 && lines.Scan() {
		_, _ = fmt.Sscanf(lines.Text(), "saved %d", &confirmed)
	}
	if err := cmd.Process.Kill(); err != nil { // SIGKILL: no handler, no deferred Close
		t.Fatal(err)
	}
	_ = cmd.Wait()
	if confirmed < 12 {
		t.Fatalf("the helper confirmed only %d results before it stopped", confirmed)
	}
	if _, err := os.Stat(path + "-wal"); err != nil {
		t.Logf("no write-ahead log was left behind (%v); the kill may have come after a checkpoint", err)
	}

	r, err := OpenRuns(ctx, path, ReadWrite)
	if err != nil {
		t.Fatalf("the run store does not open after a kill: %v", err)
	}
	defer func() { _ = r.Close() }()
	results, err := r.Results(ctx, "killed")
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(results)) < confirmed {
		t.Errorf("%d results in the store, but %d writes had returned before the kill", len(results), confirmed)
	}
	for i, res := range results {
		if res.CaseID != int64(i+1) || res.Status != ResultOK || !json.Valid(res.Response) {
			t.Fatalf("result %d is damaged: %+v", i, res)
		}
	}
	// The run is still marked as running: nothing finished it. That is how
	// a later command can tell it was interrupted.
	if run, err := r.Run(ctx, "killed"); err != nil || run.Status != RunRunning {
		t.Errorf("%+v, %v", run, err)
	}
}

// The two kinds of store are not interchangeable, and each open says so.
func TestStoresAreNotInterchangeable(t *testing.T) {
	dir := t.TempDir()
	goldenPath, runsPath := filepath.Join(dir, "cases.db"), filepath.Join(dir, "runs.db")
	g := openGolden(t, goldenPath, ReadWrite)
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	r, err := OpenRuns(ctx, runsPath, ReadWrite)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []Mode{ReadWrite, ReadOnly} {
		_, err := OpenGolden(ctx, runsPath, mode)
		wantUsage(t, err, "run store")
		_, err = OpenRuns(ctx, goldenPath, mode)
		wantUsage(t, err, "golden store")
	}
	if _, err := OpenRuns(ctx, filepath.Join(dir, "missing.db"), ReadOnly); err == nil {
		t.Error("a missing run store opened read-only")
	}
}

// TC-079, at the level of the store: everything a replay reads from the
// golden store, and everything it writes to the run store, leaves the
// golden store byte for byte as it was (AC5.5.1).
func TestRunStoreWritesLeaveTheGoldenStoreUntouched(t *testing.T) {
	g := seeded(t)
	goldenPath := g.Path()
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(goldenPath)
	if err != nil {
		t.Fatal(err)
	}

	golden := openGolden(t, goldenPath, ReadOnly)
	runs, err := OpenRuns(ctx, filepath.Join(filepath.Dir(goldenPath), "runs.db"), ReadWrite)
	if err != nil {
		t.Fatal(err)
	}
	run, err := runs.CreateRun(ctx, sampleRun())
	if err != nil {
		t.Fatal(err)
	}
	cases, err := golden.Cases(ctx, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		res := sampleResult(run.ID, c.ID)
		res.Response = c.Response
		if err := runs.SaveResult(ctx, res); err != nil {
			t.Fatal(err)
		}
		if err := runs.SaveVerdict(ctx, Verdict{RunID: run.ID, CaseID: c.ID, Status: VerdictOK, Outcome: "equivalent", Score: 1, Source: SourceIdentical}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := golden.Prompts(ctx); err != nil {
		t.Fatal(err)
	}
	if err := runs.FinishRun(ctx, run.ID, RunComplete, Totals{Cases: len(cases), Replayed: len(cases), Equivalent: len(cases)}); err != nil {
		t.Fatal(err)
	}
	if err := runs.Close(); err != nil {
		t.Fatal(err)
	}
	if err := golden.Close(); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(goldenPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Error("the golden store changed during the run")
	}
	if got := names(t, filepath.Dir(goldenPath)); !slices.Equal(got, []string{"cases.db", "runs.db"}) {
		t.Errorf("files after the run: %v", got)
	}
}

// Votes are kept with a verdict, and a run can be given its judge later.
func TestVotesAndSetJudge(t *testing.T) {
	rs, err := OpenRuns(ctx, filepath.Join(t.TempDir(), "runs.db"), ReadWrite)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rs.Close() }()
	run, err := rs.CreateRun(ctx, Run{CaseIDs: []int64{1, 2}})
	if err != nil {
		t.Fatal(err)
	}
	split := Verdict{RunID: run.ID, CaseID: 1, Status: VerdictOK, Outcome: OutcomeEquivalent, Score: 0.8, Reason: "2 of 3", Source: SourceJudge,
		Votes: []string{OutcomeRegressed, OutcomeEquivalent, OutcomeEquivalent}}
	single := Verdict{RunID: run.ID, CaseID: 2, Status: VerdictOK, Outcome: OutcomeEquivalent, Score: 1, Reason: "identical", Source: SourceIdentical}
	for _, v := range []Verdict{split, single} {
		if err := rs.SaveVerdict(ctx, v); err != nil {
			t.Fatal(err)
		}
	}
	got, err := rs.Verdicts(ctx, run.ID)
	if err != nil || len(got) != 2 || !slices.Equal(got[0].Votes, split.Votes) || got[1].Votes != nil {
		t.Errorf("verdicts: %+v, %v", got, err)
	}
	bad := split
	bad.Votes = []string{"maybe"}
	if err := rs.SaveVerdict(ctx, bad); err == nil {
		t.Error("a vote that is not an outcome was stored")
	}

	if err := rs.SetJudge(ctx, run.ID, "anthropic:claude-haiku-5-5", "abc123"); err != nil {
		t.Fatal(err)
	}
	if got, _ := rs.Run(ctx, run.ID); got.JudgeModel != "anthropic:claude-haiku-5-5" || got.JudgePromptHash != "abc123" {
		t.Errorf("run: %+v", got)
	}
	if err := rs.SetJudge(ctx, "no-such-run", "m", "h"); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown run: %v", err)
	}
	var version int
	if err := rs.db.w.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != len(runsSchema.migrations) {
		t.Errorf("run store schema version %d, %v; want %d", version, err, len(runsSchema.migrations))
	}
}
