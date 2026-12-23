// Package report turns a stored run into what people and CI systems read:
// one model of the run, and renderers for the terminal and for files.
//
// A report is built only from what the run store and the golden store
// hold, so the report of a past run can be rendered again at any time
// without sending anything.
package report

import (
	"sort"
	"strings"
	"time"

	"github.com/solasamuel/llmtap/internal/gate"
	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/replay"
	"github.com/solasamuel/llmtap/internal/stats"
	"github.com/solasamuel/llmtap/internal/store"
)

// SchemaVersion is the version of the JSON form of a Report. It changes
// when a field is removed or changes meaning, not when one is added.
const SchemaVersion = 1

// The status of one case in a report.
const (
	Equivalent   = "equivalent"
	Improved     = "improved"
	Regressed    = "regressed"
	ReplayError  = "replay_error"
	JudgeError   = "judge_error"
	NotJudged    = "not_judged"    // answered, and no verdict
	NotAttempted = "not_attempted" // no answer and no error: the run stopped first
)

// excerptRunes is how much of an answer a report quotes.
const excerptRunes = 300

// Report is a run as it is reported.
type Report struct {
	SchemaVersion int      `json:"schema_version"`
	Run           Run      `json:"run"`
	Counts        Counts   `json:"counts"`
	Cost          Cost     `json:"cost"`
	NoiseFloor    *float64 `json:"noise_floor,omitempty"` // judged baseline runs: the share judged regressed
	Changes       []string `json:"changes"`               // how the requests differed from the captured ones
	Warnings      []string `json:"warnings"`
	// Notes say how the run was sent where that differs from what was
	// asked for or needs saying: sampling that could not be pinned, what
	// was done with thinking blocks.
	Notes []string `json:"notes,omitempty"`
	Gate  Gate     `json:"gate"`
	Cases []Case   `json:"cases"`
	// Skipped are selected cases that were left out of the run because the
	// model would have rejected them. They are in none of the counts.
	Skipped []Skipped `json:"skipped,omitempty"`
	// Served says which model a local server was serving when the cases
	// were captured and when they were replayed. Nil when neither is known.
	Served *Served `json:"served,omitempty"`
	// Throughput sets the prefill and decode rates of the captured calls
	// beside those of their replayed answers, for the cases the run has
	// an answer for. Nil when neither side carries timings. Nothing is
	// gated on it.
	Throughput *stats.ThroughputComparison `json:"throughput,omitempty"`
	// Agents gives the counts per agent when the run's cases come from
	// more than one: labelled agents by name, then the cases without a
	// label. Nil when they all come from one agent, or from none.
	Agents []AgentCounts `json:"agents,omitempty"`
}

// AgentCounts are the cases of one agent in a run by what became of them.
type AgentCounts struct {
	Agent  string `json:"agent"` // "" for the cases without a label
	Counts Counts `json:"counts"`
}

// Served compares the served identity of the cases with that of the run.
type Served struct {
	// Captured are the identities the run's cases were captured under,
	// most cases first, and Unknown the cases with none.
	Captured []ServedCases `json:"captured"`
	Unknown  int           `json:"unknown,omitempty"`
	// Target is what the run replayed against.
	Target *model.ServedModel `json:"target,omitempty"`
	// Same: every case was captured under Target.
	Same bool `json:"same"`
	// ChangedTo is what the server was found to be serving instead, when
	// that changed during the run.
	ChangedTo *model.ServedModel `json:"changed_to,omitempty"`
}

// ServedCases is an identity and the number of the run's cases captured
// under it.
type ServedCases struct {
	Identity model.ServedModel `json:"identity"`
	Cases    int               `json:"cases"`
}

// served builds the comparison of identities for a run.
func served(run store.Run, ids []int64, cases map[int64]model.Case) *Served {
	s := &Served{Captured: []ServedCases{}, Target: run.TargetIdentity, ChangedTo: run.ChangedIdentity}
	for _, id := range ids {
		c, ok := cases[id]
		if !ok || c.ServedModel == nil {
			s.Unknown++
			continue
		}
		at := -1
		for i := range s.Captured {
			if s.Captured[i].Identity.Equal(*c.ServedModel) {
				at = i
				break
			}
		}
		if at < 0 {
			s.Captured = append(s.Captured, ServedCases{Identity: *c.ServedModel})
			at = len(s.Captured) - 1
		}
		s.Captured[at].Cases++
	}
	if s.Target == nil && s.ChangedTo == nil && len(s.Captured) == 0 {
		return nil
	}
	sort.SliceStable(s.Captured, func(i, j int) bool { return s.Captured[i].Cases > s.Captured[j].Cases })
	s.Same = s.Target != nil && s.Unknown == 0 && len(s.Captured) == 1 && s.Captured[0].Identity.Equal(*s.Target)
	return s
}

// Skipped is a case that was not sent, and why.
type Skipped struct {
	ID     int64         `json:"id"`
	Model  string        `json:"model"` // the model it would have been replayed on
	Issues []store.Issue `json:"issues"`
}

// Run identifies the run and says what it did.
type Run struct {
	ID              string         `json:"id"`
	Status          string         `json:"status"` // complete | incomplete | running
	StartedAt       time.Time      `json:"started_at"`
	FinishedAt      *time.Time     `json:"finished_at,omitempty"`
	DurationMs      int64          `json:"duration_ms"`
	Version         string         `json:"llmtap_version"`
	Override        model.Override `json:"override"`
	Baseline        bool           `json:"baseline"` // nothing was changed
	Judged          bool           `json:"judged"`
	JudgeModel      string         `json:"judge_model,omitempty"`
	JudgePromptHash string         `json:"judge_prompt_hash,omitempty"`
}

// Counts are the cases of a run by what became of them. Cases is the sum
// of Replayed, ReplayErrors and NotAttempted; Replayed is the sum of the
// three outcomes, JudgeErrors and NotJudged.
type Counts struct {
	Cases        int `json:"cases"`
	Replayed     int `json:"replayed"`
	ReplayErrors int `json:"replay_errors"`
	NotAttempted int `json:"not_attempted"`
	Equivalent   int `json:"equivalent"`
	Improved     int `json:"improved"`
	Regressed    int `json:"regressed"`
	JudgeErrors  int `json:"judge_errors"`
	NotJudged    int `json:"not_judged"`
}

// Cost is what the run spent. What has no price is counted, never added
// in as zero.
type Cost struct {
	ReplayUSD float64 `json:"replay_usd"`
	JudgeUSD  float64 `json:"judge_usd"`
	// FreeReplies are the replies that cost nothing because their route
	// is free. They are part of ReplayUSD, as exactly zero.
	FreeReplies     int            `json:"free_replies,omitempty"`
	UnknownReplies  int            `json:"unknown_replies"`          // replies with no price
	UnknownModels   map[string]int `json:"unknown_models,omitempty"` // those replies, by model
	UnknownVerdicts int            `json:"unknown_verdicts"`         // judged with a judge that has no price
}

// Gate is the decision a run comes to.
type Gate struct {
	Exit    int         `json:"exit"`
	Passed  bool        `json:"passed"`
	Summary string      `json:"summary"`
	Reasons []string    `json:"reasons"` // everything that is wrong, the cause of the exit code first
	Policy  gate.Policy `json:"policy"`
}

// Case is one case of the run.
type Case struct {
	ID           int64    `json:"id"`
	Agent        string   `json:"agent,omitempty"`        // the agent label it was captured with
	Model        string   `json:"model,omitempty"`        // as captured
	ReplayModel  string   `json:"replay_model,omitempty"` // as replayed
	Status       string   `json:"status"`
	Score        *float64 `json:"score,omitempty"`
	Reason       string   `json:"reason,omitempty"`
	Source       string   `json:"source,omitempty"` // judge | identical | structural
	Inconsistent bool     `json:"inconsistent,omitempty"`
	Votes        []string `json:"votes,omitempty"`
	ErrorKind    string   `json:"error_kind,omitempty"`
	Error        string   `json:"error,omitempty"`
	LatencyMs    int64    `json:"latency_ms,omitempty"`
	CostUSD      *float64 `json:"cost_usd,omitempty"`
	JudgeCostUSD *float64 `json:"judge_cost_usd,omitempty"`
	// Adapted lists what was rewritten in the request so that the model
	// would accept it.
	Adapted []string `json:"adapted,omitempty"`
	// StopChange is "end_turn → max_tokens" when the new answer stopped
	// for another reason than the captured one.
	StopChange string `json:"stop_change,omitempty"`
	// ServerTools: the request offers tools the provider runs, such as
	// web search. Their results are live, so the answer can change
	// between two runs of the same request.
	ServerTools bool   `json:"server_tools,omitempty"`
	Original    string `json:"original,omitempty"` // excerpts, for regressed cases only
	New         string `json:"new,omitempty"`
}

// Input is everything a report is built from.
type Input struct {
	Run      store.Run
	Results  []store.Result
	Verdicts []store.Verdict
	Cases    []model.Case // the run's cases from the golden store; any that are gone are reported without a model

	// StopReason gives why a replayed answer stopped, or "".
	StopReason func(c model.Case, res store.Result) string

	Changes  []string
	Warnings []string
	Policy   gate.Policy // the zero value means gate.Default()

	// Original and Answer give the text of the captured and the new
	// answer. Either may be nil, and then no excerpt is quoted.
	Original func(model.Case) string
	Answer   func(model.Case, store.Result) string

	// Scrub is applied to every piece of model or provider output the
	// report quotes. Replies are stored as they arrived; a report may be
	// pasted into a pull request.
	Scrub func(string) string
}

// Build makes the report of a run. It counts from the stored results and
// verdicts and not from the run's saved totals, so that every figure in a
// report can be checked against its list of cases.
func Build(in Input) Report {
	scrub := in.Scrub
	if scrub == nil {
		scrub = func(s string) string { return s }
	}
	run := in.Run
	r := Report{
		SchemaVersion: SchemaVersion,
		Run: Run{
			ID: run.ID, Status: run.Status, StartedAt: run.StartedAt, Version: run.Version, Override: run.Override,
			Baseline: run.Override.IsZero(), Judged: run.JudgeModel != "",
			JudgeModel: run.JudgeModel, JudgePromptHash: run.JudgePromptHash,
		},
		Changes: append([]string{}, in.Changes...), Warnings: append([]string{}, in.Warnings...),
		Cases: []Case{}, Notes: append([]string(nil), run.Compat.Notes...),
	}
	for _, s := range run.Compat.Skipped {
		r.Skipped = append(r.Skipped, Skipped{ID: s.CaseID, Model: s.Model, Issues: s.Issues})
	}
	if !run.FinishedAt.IsZero() {
		end := run.FinishedAt
		r.Run.FinishedAt, r.Run.DurationMs = &end, end.Sub(run.StartedAt).Milliseconds()
	}

	cases := make(map[int64]model.Case, len(in.Cases))
	for _, c := range in.Cases {
		cases[c.ID] = c
	}
	results := make(map[int64]store.Result, len(in.Results))
	for _, res := range in.Results {
		results[res.CaseID] = res
	}
	verdicts := make(map[int64]store.Verdict, len(in.Verdicts))
	for _, v := range in.Verdicts {
		verdicts[v.CaseID] = v
	}
	ids := append([]int64{}, run.CaseIDs...)
	if len(ids) == 0 { // a run stored without its case list
		for id := range results {
			ids = append(ids, id)
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	}

	r.Counts.Cases = len(ids)
	r.Served = served(run, ids, cases)
	var capturedTimings, replayedTimings []model.Timings
	for _, id := range ids {
		res, answered := results[id]
		if !answered || res.Status != store.ResultOK {
			continue
		}
		if c, known := cases[id]; known && c.Timings != nil {
			capturedTimings = append(capturedTimings, *c.Timings)
		}
		if res.Timings != nil {
			replayedTimings = append(replayedTimings, *res.Timings)
		}
	}
	r.Throughput = stats.CompareThroughput(capturedTimings, replayedTimings)
	var lowest *float64
	for _, id := range ids {
		c, known := cases[id]
		out := Case{ID: id}
		if known {
			out.Agent = c.Agent
			out.Model, out.ReplayModel = c.Model, replay.ReplayModel(c, run.Override)
			for _, tool := range c.Canonical.Tools {
				out.ServerTools = out.ServerTools || tool.Type != ""
			}
		}
		res, answered := results[id]
		out.Adapted = res.Adapted
		switch {
		case !answered:
			out.Status = NotAttempted
			r.Counts.NotAttempted++
		case res.Status != store.ResultOK:
			out.Status, out.ErrorKind, out.Error = ReplayError, res.ErrorKind, scrub(res.Error)
			r.Counts.ReplayErrors++
		default:
			r.Counts.Replayed++
			out.LatencyMs, out.CostUSD = res.LatencyMs, res.CostUSD
			if known && in.StopReason != nil {
				was := c.Output.ProviderStopReason
				if was == "" {
					was = c.Output.StopReason
				}
				if is := in.StopReason(c, res); was != "" && is != "" && was != is {
					out.StopChange = was + " → " + is
				}
			}
			if res.Free {
				r.Cost.FreeReplies++
			}
			if res.CostUSD != nil {
				r.Cost.ReplayUSD += *res.CostUSD
			} else {
				r.Cost.UnknownReplies++
				if r.Cost.UnknownModels == nil {
					r.Cost.UnknownModels = map[string]int{}
				}
				r.Cost.UnknownModels[out.ReplayModel]++
			}
			v, judged := verdicts[id]
			if !judged {
				out.Status = NotJudged
				r.Counts.NotJudged++
				break
			}
			out.Source, out.Votes, out.JudgeCostUSD = v.Source, v.Votes, v.JudgeCostUSD
			out.Reason = scrub(v.Reason)
			switch {
			case v.JudgeCostUSD != nil:
				r.Cost.JudgeUSD += *v.JudgeCostUSD
			case v.Status != store.VerdictOK || v.Source == store.SourceJudge:
				r.Cost.UnknownVerdicts++
			}
			if v.Status != store.VerdictOK {
				out.Status = JudgeError
				r.Counts.JudgeErrors++
				break
			}
			score := v.Score
			if lowest == nil || score < *lowest {
				lowest = &score
			}
			out.Status, out.Score, out.Inconsistent = v.Outcome, &score, v.Inconsistent
			switch v.Outcome {
			case store.OutcomeEquivalent:
				r.Counts.Equivalent++
			case store.OutcomeImproved:
				r.Counts.Improved++
			case store.OutcomeRegressed:
				r.Counts.Regressed++
				if known && in.Original != nil {
					out.Original = excerpt(scrub(in.Original(c)))
				}
				if known && in.Answer != nil {
					out.New = excerpt(scrub(in.Answer(c, res)))
				}
			}
		}
		r.Cases = append(r.Cases, out)
	}
	r.Agents = byAgent(r.Cases)
	if n := r.Counts.Equivalent + r.Counts.Improved + r.Counts.Regressed; r.Run.Judged && r.Run.Baseline && n > 0 {
		floor := float64(r.Counts.Regressed) / float64(n)
		r.NoiseFloor = &floor
	}

	policy := in.Policy
	if policy.FailOn == "" {
		policy = gate.Default()
	}
	n := r.Counts
	d := gate.Evaluate(policy, gate.Input{
		Judged: r.Run.Judged, Baseline: r.Run.Baseline, Incomplete: run.Status != store.RunComplete,
		Cases: n.Cases, Replayed: n.Replayed, ReplayErrors: n.ReplayErrors, NotAttempted: n.NotAttempted,
		Verdicts: n.Judged(), Regressed: n.Regressed, LowestScore: lowest, JudgeErrors: n.JudgeErrors, NotJudged: n.NotJudged,
	})
	r.Gate = Gate{Exit: d.Exit, Passed: d.Passed(), Summary: d.Summary(), Reasons: append([]string{}, d.Reasons...), Policy: policy}
	return r
}

// excerpt puts text on one line and cuts it to a length worth quoting.
func excerpt(s string) string {
	flat := strings.Join(strings.Fields(s), " ")
	if r := []rune(flat); len(r) > excerptRunes {
		return string(r[:excerptRunes]) + " …"
	}
	return flat
}

// Judged is how many cases have a valid verdict.
func (c Counts) Judged() int { return c.Equivalent + c.Improved + c.Regressed }

// byAgent counts the cases per agent. It returns nil unless they come
// from more than one agent, counting the cases without a label as one.
func byAgent(cases []Case) []AgentCounts {
	counts := map[string]*Counts{}
	for _, c := range cases {
		n := counts[c.Agent]
		if n == nil {
			n = &Counts{}
			counts[c.Agent] = n
		}
		n.Cases++
		switch c.Status {
		case NotAttempted:
			n.NotAttempted++
			continue
		case ReplayError:
			n.ReplayErrors++
			continue
		case Equivalent:
			n.Equivalent++
		case Improved:
			n.Improved++
		case Regressed:
			n.Regressed++
		case JudgeError:
			n.JudgeErrors++
		case NotJudged:
			n.NotJudged++
		}
		n.Replayed++
	}
	if len(counts) < 2 {
		return nil
	}
	names := make([]string, 0, len(counts))
	for name := range counts {
		names = append(names, name)
	}
	// By name, the cases without a label last.
	sort.Slice(names, func(a, b int) bool {
		if (names[a] == "") != (names[b] == "") {
			return names[b] == ""
		}
		return names[a] < names[b]
	})
	out := make([]AgentCounts, len(names))
	for i, name := range names {
		out[i] = AgentCounts{Agent: name, Counts: *counts[name]}
	}
	return out
}

// AgentName is how an agent is shown: its label, or "(none)" for the
// cases without one.
func AgentName(agent string) string {
	if agent == "" {
		return "(none)"
	}
	return agent
}
