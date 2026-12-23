package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/solasamuel/llmtap/internal/jsonx"
	"github.com/solasamuel/llmtap/internal/model"
)

var runsSchema = schema{kind: "run", appID: appIDRuns, migrations: mustMigrations("runs")}

// Runs is the store of replay runs. It is local working state and is not
// meant to be committed; it lives in the state directory.
type Runs struct {
	db *db
}

// OpenRuns opens the run store at path.
func OpenRuns(ctx context.Context, path string, mode Mode) (*Runs, error) {
	d, err := open(ctx, path, mode, runsSchema)
	if err != nil {
		return nil, err
	}
	return &Runs{db: d}, nil
}

// Path is the path the store was opened with.
func (r *Runs) Path() string { return r.db.path }

// Close releases the store.
func (r *Runs) Close() error { return r.db.close() }

// Run statuses. A run that is still "running" long after it started was
// interrupted: nothing got the chance to finish it.
const (
	RunRunning    = "running"
	RunComplete   = "complete"   // every selected case has a result
	RunIncomplete = "incomplete" // stopped early, for example by a cost limit
)

// Run is one replay of a set of cases under one override.
type Run struct {
	ID         string    `json:"id"`
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at,omitzero"`
	Status     string    `json:"status"`
	// Override is the change under test and Filter the cases it was tried
	// on; together they say what the run was.
	Override model.Override `json:"override"`
	Filter   Filter         `json:"filter"`
	// CaseIDs are the cases the filter, the sample and the limit selected
	// when the run started. A resumed run works from this list, so it
	// covers the same cases even if the golden store has grown since.
	CaseIDs         []int64 `json:"case_ids"`
	JudgeModel      string  `json:"judge_model"`
	JudgePromptHash string  `json:"judge_prompt_hash"`
	Version         string  `json:"llmtap_version"`
	Totals          Totals  `json:"totals"`
	// Compat is what the pre-flight check decided before the run started.
	Compat Compat `json:"compat"`
	// TargetIdentity is what the run's replay target was serving, read
	// before the first request; nil when the target cannot say.
	TargetIdentity *model.ServedModel `json:"target_identity,omitempty"`
	// ChangedIdentity is what the target was found to be serving instead,
	// when that changed during the run and stopped it.
	ChangedIdentity *model.ServedModel `json:"changed_identity,omitempty"`
	// DispatchOrder is the order the cases are sent in: "default" or
	// "prefix". It never changes which cases the run covers.
	DispatchOrder string `json:"dispatch_order"`
}

// Compat records how a run deals with what its model does not accept. It
// is decided once, before the first request, and a resumed run keeps it.
type Compat struct {
	// Adapt: requests are rewritten where the model has an equivalent.
	Adapt bool `json:"adapt,omitempty"`
	// SoftTemperature: the override's temperature came from
	// --temperature-zero, a request to pin sampling where that is
	// possible. It is left out for a model that rejects it.
	SoftTemperature bool `json:"soft_temperature,omitempty"`
	// Skipped are the selected cases that are not part of the run because
	// the model would reject them. They are not in CaseIDs.
	Skipped []Skipped `json:"skipped,omitempty"`
	// ModelMap gives, for cases captured through a cloud platform, the
	// Claude API model each platform model id is replayed as.
	ModelMap map[string]string `json:"model_map,omitempty"`
	// Notes are things the report should say about how the run was sent.
	Notes []string `json:"notes,omitempty"`
}

// Skipped is a case left out of a run, and why.
type Skipped struct {
	CaseID int64   `json:"id"`
	Model  string  `json:"model"` // the model it would have been replayed on
	Issues []Issue `json:"issues"`
}

// Issue is one reason a model would reject a request.
type Issue struct {
	Code   string `json:"code"`
	Reason string `json:"reason"`
}

// Totals summarises a finished run.
type Totals struct {
	Cases        int `json:"cases"` // selected by the filter
	Replayed     int `json:"replayed"`
	ReplayErrors int `json:"replay_errors"`
	Equivalent   int `json:"equivalent"`
	Improved     int `json:"improved"`
	Regressed    int `json:"regressed"`
	JudgeErrors  int `json:"judge_errors"`
	// UnknownCost counts replayed cases whose model has no price. Their
	// cost is not in ReplayCostUSD; it is unknown, not zero.
	// UnknownJudgeCost is the same for verdicts and JudgeCostUSD.
	UnknownCost      int     `json:"unknown_cost"`
	UnknownJudgeCost int     `json:"unknown_judge_cost"`
	ReplayCostUSD    float64 `json:"replay_cost_usd"`
	JudgeCostUSD     float64 `json:"judge_cost_usd"`
}

// Result statuses.
const (
	ResultOK          = "ok"
	ResultReplayError = "replay_error"
)

// Result is what replaying one case produced.
type Result struct {
	RunID     string          `json:"run_id"`
	CaseID    int64           `json:"case_id"`
	Status    string          `json:"status"`
	Response  json.RawMessage `json:"response,omitempty"`   // non-streaming shape; nil on error
	ErrorKind string          `json:"error_kind,omitempty"` // a short class, such as "timeout"; empty when ok
	Error     string          `json:"error,omitempty"`
	LatencyMs int64           `json:"latency_ms"`
	Usage     model.Usage     `json:"usage"`
	CostUSD   *float64        `json:"cost_usd"` // nil: unknown
	// Adapted lists what was rewritten in the request so that the model
	// would accept it. Empty when it was sent as the override left it.
	Adapted []string `json:"adapted,omitempty"`
	// Timings are the server's prefill and decode figures for the answer,
	// or nil when it reported none.
	Timings *model.Timings `json:"timings,omitempty"`
	// Free: the answer cost nothing because its route is free. CostUSD is
	// then exactly zero.
	Free bool `json:"free,omitempty"`
}

// Verdict statuses, outcomes and sources.
const (
	VerdictOK         = "ok"
	VerdictJudgeError = "judge_error"

	OutcomeEquivalent = "equivalent"
	OutcomeImproved   = "improved"
	OutcomeRegressed  = "regressed"

	SourceJudge      = "judge"      // the judge model compared the two outputs
	SourceIdentical  = "identical"  // the outputs were the same; no judge call
	SourceStructural = "structural" // decided from structure, such as a different tool call
)

// Verdict is the comparison of one case's replayed output with its
// captured one.
type Verdict struct {
	RunID        string  `json:"run_id"`
	CaseID       int64   `json:"case_id"`
	Status       string  `json:"status"`
	Outcome      string  `json:"outcome,omitempty"`
	Score        float64 `json:"score"`
	Reason       string  `json:"reason,omitempty"`
	Source       string  `json:"source,omitempty"`
	Inconsistent bool    `json:"inconsistent"` // the outcome and the score disagree
	// Votes are the outcomes of the separate judge calls, when more than
	// one was asked for. They differ when the judge did not agree with itself.
	Votes        []string `json:"votes,omitempty"`
	JudgeCostUSD *float64 `json:"judge_cost_usd"`
	Raw          string   `json:"raw,omitempty"`
}

// newRunID makes an id that sorts by start time and cannot collide in
// practice: the start time to the second, then six random hex characters.
func newRunID(started time.Time) (string, error) {
	var b [3]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return started.UTC().Format("20060102T150405Z") + "-" + hex.EncodeToString(b[:]), nil
}

// CreateRun records the start of a run and returns it as stored. A run
// with no id gets one; with no start time, it starts now.
func (r *Runs) CreateRun(ctx context.Context, run Run) (Run, error) {
	if r.db.w == nil {
		return Run{}, errReadOnly
	}
	if run.StartedAt.IsZero() {
		run.StartedAt = time.Now()
	}
	run.StartedAt = run.StartedAt.UTC().Round(0)
	run.FinishedAt, run.Status, run.Totals = time.Time{}, RunRunning, Totals{}
	if run.ID == "" {
		id, err := newRunID(run.StartedAt)
		if err != nil {
			return Run{}, fmt.Errorf("store: run id: %w", err)
		}
		run.ID = id
	}
	if run.CaseIDs == nil {
		run.CaseIDs = []int64{}
	}
	enc := make([]string, 0, 5)
	for _, v := range []any{run.Override, run.Filter, run.Totals, run.CaseIDs, run.Compat} {
		b, err := jsonx.Marshal(v)
		if err != nil {
			return Run{}, fmt.Errorf("store: encode run: %w", err)
		}
		enc = append(enc, string(b))
	}
	target, err := identityColumn(run.TargetIdentity)
	if err != nil {
		return Run{}, fmt.Errorf("store: encode run: %w", err)
	}
	if run.DispatchOrder == "" {
		run.DispatchOrder = "default"
	}
	_, err = r.db.w.ExecContext(ctx, `INSERT INTO runs
  (id, started_at, status, override, filter, case_ids, judge_model, judge_prompt_hash, llmtap_version, totals, compat, target_identity, dispatch_order)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		run.ID, formatTime(run.StartedAt), run.Status, enc[0], enc[1], enc[3], run.JudgeModel, run.JudgePromptHash, run.Version, enc[2], enc[4], target, run.DispatchOrder)
	if err != nil {
		return Run{}, fmt.Errorf("store: create run %s: %w", run.ID, err)
	}
	// Read it back: what callers hold is then exactly what is stored.
	return r.Run(ctx, run.ID)
}

// FinishRun records how a run ended: RunComplete or RunIncomplete, with its totals.
func (r *Runs) FinishRun(ctx context.Context, id, status string, totals Totals) error {
	if r.db.w == nil {
		return errReadOnly
	}
	if status != RunComplete && status != RunIncomplete {
		return fmt.Errorf("store: a run finishes as %q or %q, not %q", RunComplete, RunIncomplete, status)
	}
	enc, err := jsonx.Marshal(totals)
	if err != nil {
		return err
	}
	res, err := r.db.w.ExecContext(ctx, `UPDATE runs SET status = ?, finished_at = ?, totals = ? WHERE id = ?`,
		status, formatTime(time.Now()), string(enc), id)
	if err != nil {
		return fmt.Errorf("store: finish run %s: %w", id, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("run %s: %w", id, ErrNotFound)
	}
	return nil
}

// SetJudge records which judge a run uses: the model and the version of
// the prompt. A run started without a judge gets one when it is first
// judged.
func (r *Runs) SetJudge(ctx context.Context, id, judgeModel, promptHash string) error {
	if r.db.w == nil {
		return errReadOnly
	}
	res, err := r.db.w.ExecContext(ctx, `UPDATE runs SET judge_model = ?, judge_prompt_hash = ? WHERE id = ?`, judgeModel, promptHash, id)
	if err != nil {
		return fmt.Errorf("store: set the judge of run %s: %w", id, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("run %s: %w", id, ErrNotFound)
	}
	return nil
}

// ServedChanged records that the run's target was found to be serving to
// instead of what the run started against. nil clears the record, for a
// run that is resumed against its original target.
func (r *Runs) ServedChanged(ctx context.Context, id string, to *model.ServedModel) error {
	if r.db.w == nil {
		return errReadOnly
	}
	col, err := identityColumn(to)
	if err != nil {
		return err
	}
	res, err := r.db.w.ExecContext(ctx, `UPDATE runs SET changed_identity = ? WHERE id = ?`, col, id)
	if err != nil {
		return fmt.Errorf("store: record the served model of run %s: %w", id, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("run %s: %w", id, ErrNotFound)
	}
	return nil
}

const selectRun = `SELECT id, started_at, finished_at, status, override, filter, case_ids, judge_model, judge_prompt_hash, llmtap_version, totals, compat, target_identity, changed_identity, dispatch_order FROM runs`

func scanRun(s scanner) (Run, error) {
	var run Run
	var started, override, filter, caseIDs, totals, compat string
	var finished, target, changed sql.NullString
	if err := s.Scan(&run.ID, &started, &finished, &run.Status, &override, &filter, &caseIDs, &run.JudgeModel, &run.JudgePromptHash, &run.Version, &totals, &compat, &target, &changed, &run.DispatchOrder); err != nil {
		return Run{}, err
	}
	var err error
	if run.TargetIdentity, err = scanIdentity(target); err != nil {
		return Run{}, fmt.Errorf("run %s: target_identity: %w", run.ID, err)
	}
	if run.ChangedIdentity, err = scanIdentity(changed); err != nil {
		return Run{}, fmt.Errorf("run %s: changed_identity: %w", run.ID, err)
	}
	if run.StartedAt, err = parseTime(started); err != nil {
		return Run{}, fmt.Errorf("run %s: started_at: %w", run.ID, err)
	}
	if finished.Valid {
		if run.FinishedAt, err = parseTime(finished.String); err != nil {
			return Run{}, fmt.Errorf("run %s: finished_at: %w", run.ID, err)
		}
	}
	for column, into := range map[string]struct {
		text string
		v    any
	}{"override": {override, &run.Override}, "filter": {filter, &run.Filter}, "totals": {totals, &run.Totals}, "case_ids": {caseIDs, &run.CaseIDs}, "compat": {compat, &run.Compat}} {
		if err := json.Unmarshal([]byte(into.text), into.v); err != nil {
			return Run{}, fmt.Errorf("run %s: %s: %w", run.ID, column, err)
		}
	}
	return run, nil
}

// Run loads one run. It returns ErrNotFound if there is none.
func (r *Runs) Run(ctx context.Context, id string) (Run, error) {
	run, err := scanRun(r.reader().QueryRowContext(ctx, selectRun+` WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Run{}, fmt.Errorf("run %s: %w", id, ErrNotFound)
	}
	return run, err
}

// reader is where reads go. A store open for writing reads through its
// writer, so that a caller always sees what it has just written.
func (r *Runs) reader() *sql.DB {
	if r.db.w != nil {
		return r.db.w
	}
	return r.db.r
}

// Runs lists runs, the most recently started first. A limit of 0 lists all.
func (r *Runs) Runs(ctx context.Context, limit int) ([]Run, error) {
	if limit <= 0 {
		limit = -1
	}
	rows, err := r.reader().QueryContext(ctx, selectRun+` ORDER BY started_at DESC, id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Run
	for rows.Next() {
		run, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, run)
	}
	return out, rows.Err()
}

// SaveResult stores the result of replaying one case. It is committed
// before SaveResult returns, so a crash loses at most the replays that
// were still in flight. Saving a case's result again replaces it.
func (r *Runs) SaveResult(ctx context.Context, res Result) error {
	if r.db.w == nil {
		return errReadOnly
	}
	if res.Status != ResultOK && res.Status != ResultReplayError {
		return fmt.Errorf("store: result status %q is not %q or %q", res.Status, ResultOK, ResultReplayError)
	}
	var response, cost any
	if res.Response != nil {
		if !json.Valid(res.Response) {
			return fmt.Errorf("store: the response of case %d is not valid JSON", res.CaseID)
		}
		response = string(res.Response)
	}
	if res.CostUSD != nil {
		cost = *res.CostUSD
	}
	adapted := res.Adapted
	if adapted == nil {
		adapted = []string{}
	}
	adaptedJSON, err := jsonx.Marshal(adapted)
	if err != nil {
		return fmt.Errorf("store: encode result of case %d: %w", res.CaseID, err)
	}
	timings, err := timingsColumn(res.Timings)
	if err != nil {
		return fmt.Errorf("store: encode result of case %d: %w", res.CaseID, err)
	}
	_, err = r.db.w.ExecContext(ctx, `INSERT OR REPLACE INTO results
  (run_id, case_id, status, response, error_kind, error, latency_ms, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, cost_usd, adapted, usage_unknown, timings, free)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		res.RunID, res.CaseID, res.Status, response, res.ErrorKind, res.Error, res.LatencyMs,
		res.Usage.InputTokens, res.Usage.OutputTokens, res.Usage.CacheReadTokens, res.Usage.CacheWriteTokens, cost, string(adaptedJSON), res.Usage.Unknown, timings, res.Free)
	if err != nil {
		return fmt.Errorf("store: save result of case %d in run %s: %w", res.CaseID, res.RunID, err)
	}
	return nil
}

// Results returns a run's results, ordered by case id.
func (r *Runs) Results(ctx context.Context, runID string) ([]Result, error) {
	rows, err := r.reader().QueryContext(ctx, `SELECT run_id, case_id, status, response, error_kind, error, latency_ms,
  input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, cost_usd, adapted, usage_unknown, timings, free
FROM results WHERE run_id = ? ORDER BY case_id`, runID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Result
	for rows.Next() {
		var res Result
		var response sql.NullString
		var cost sql.NullFloat64
		var adapted string
		var timings sql.NullString
		if err := rows.Scan(&res.RunID, &res.CaseID, &res.Status, &response, &res.ErrorKind, &res.Error, &res.LatencyMs,
			&res.Usage.InputTokens, &res.Usage.OutputTokens, &res.Usage.CacheReadTokens, &res.Usage.CacheWriteTokens, &cost, &adapted, &res.Usage.Unknown, &timings, &res.Free); err != nil {
			return nil, err
		}
		if res.Timings, err = scanTimings(timings); err != nil {
			return nil, fmt.Errorf("result of case %d in run %s: timings: %w", res.CaseID, runID, err)
		}
		if err := json.Unmarshal([]byte(adapted), &res.Adapted); err != nil {
			return nil, fmt.Errorf("result of case %d in run %s: adapted: %w", res.CaseID, runID, err)
		}
		if len(res.Adapted) == 0 {
			res.Adapted = nil
		}
		if response.Valid {
			res.Response = json.RawMessage(response.String)
		}
		if cost.Valid {
			res.CostUSD = &cost.Float64
		}
		out = append(out, res)
	}
	return out, rows.Err()
}

var (
	outcomes = []string{OutcomeEquivalent, OutcomeImproved, OutcomeRegressed}
	sources  = []string{SourceJudge, SourceIdentical, SourceStructural}
)

// SaveVerdict stores the verdict on one case, committed before it returns.
// A verdict with status VerdictOK has an outcome and a source; one with
// VerdictJudgeError has neither.
func (r *Runs) SaveVerdict(ctx context.Context, v Verdict) error {
	if r.db.w == nil {
		return errReadOnly
	}
	switch v.Status {
	case VerdictOK:
		if !slices.Contains(outcomes, v.Outcome) || !slices.Contains(sources, v.Source) {
			return fmt.Errorf("store: a verdict needs an outcome (%v) and a source (%v); got %q and %q", outcomes, sources, v.Outcome, v.Source)
		}
	case VerdictJudgeError:
		if v.Outcome != "" {
			return errors.New("store: a judge error has no outcome")
		}
	default:
		return fmt.Errorf("store: verdict status %q is not %q or %q", v.Status, VerdictOK, VerdictJudgeError)
	}
	var cost any
	if v.JudgeCostUSD != nil {
		cost = *v.JudgeCostUSD
	}
	for _, vote := range v.Votes {
		if !slices.Contains(outcomes, vote) {
			return fmt.Errorf("store: a vote is one of %v, not %q", outcomes, vote)
		}
	}
	votes, err := jsonx.Marshal(append([]string{}, v.Votes...))
	if err != nil {
		return err
	}
	_, err = r.db.w.ExecContext(ctx, `INSERT OR REPLACE INTO verdicts
  (run_id, case_id, status, outcome, score, reason, source, inconsistent, judge_cost_usd, raw, votes)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		v.RunID, v.CaseID, v.Status, v.Outcome, v.Score, v.Reason, v.Source, v.Inconsistent, cost, v.Raw, string(votes))
	if err != nil {
		return fmt.Errorf("store: save verdict on case %d in run %s: %w", v.CaseID, v.RunID, err)
	}
	return nil
}

// Verdicts returns a run's verdicts, ordered by case id.
func (r *Runs) Verdicts(ctx context.Context, runID string) ([]Verdict, error) {
	rows, err := r.reader().QueryContext(ctx, `SELECT run_id, case_id, status, outcome, score, reason, source, inconsistent, judge_cost_usd, raw, votes
FROM verdicts WHERE run_id = ? ORDER BY case_id`, runID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Verdict
	for rows.Next() {
		var v Verdict
		var cost sql.NullFloat64
		var votes string
		if err := rows.Scan(&v.RunID, &v.CaseID, &v.Status, &v.Outcome, &v.Score, &v.Reason, &v.Source, &v.Inconsistent, &cost, &v.Raw, &votes); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(votes), &v.Votes); err != nil {
			return nil, fmt.Errorf("verdict on case %d: votes: %w", v.CaseID, err)
		}
		if len(v.Votes) == 0 {
			v.Votes = nil
		}
		if cost.Valid {
			v.JudgeCostUSD = &cost.Float64
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
