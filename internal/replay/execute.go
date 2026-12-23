package replay

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/solasamuel/llmtap/internal/adapter"
	"github.com/solasamuel/llmtap/internal/capability"
	"github.com/solasamuel/llmtap/internal/judge"
	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/provider"
	"github.com/solasamuel/llmtap/internal/store"
)

// Error kinds the executor adds to the provider client's own.
const (
	KindPatchNoMatch   = "patch_no_match" // a prompt patch found nothing in this case's prompt
	KindUntranslatable = "untranslatable" // the case cannot be sent to another provider
	KindBuild          = "build"          // the request could not be built
	KindBadResponse    = "bad_response"   // a 2xx reply that is not a response
	// KindExternalReference: the provider refused a case that points at a
	// file or a container it held when the case was captured.
	KindExternalReference = "external_reference"
	// KindIncompatible: the model would reject the request, so it was
	// not sent.
	KindIncompatible = "incompatible"
)

// Why a run ended before every case had a result.
const (
	StoppedInterrupted = "interrupted"
	StoppedBudget      = "budget"
	// StoppedDuration: the run reached its time limit.
	StoppedDuration = "max_duration"
	// StoppedServedChanged: the server began serving another model.
	StoppedServedChanged = "served_changed"
)

// costSlack keeps ten replies of one cent from falling a rounding error
// short of a ten-cent cap.
const costSlack = 1e-9

// Options describes one execution of a run.
type Options struct {
	Cases    []model.Case
	Override model.Override
	Adapters adapter.Registry
	Client   *provider.Client
	Runs     *store.Runs
	RunID    string
	// Headers replace the versioning headers stored with each case.
	Headers http.Header
	// Caps says what a model accepts; nil means nothing is checked.
	// Compat is the run's own record of how to deal with what it does not.
	Caps   func(model string) capability.Caps
	Compat store.Compat

	// Target says where a case is sent when that is not the provider's own
	// API with the client's credential: the upstream and credential source
	// of a configured route. Nil, or a nil result, means the client's own.
	Target func(model.Case) *provider.Target

	Concurrency int     // requests in flight at once; at least 1
	RPS         float64 // requests started per second; 0 for no limit

	// Done names the cases that already have a result in this run. They
	// are not sent again.
	Done map[int64]bool

	// Price gives the cost of a response, and false if the model's price
	// is not known. Nil means no price is known.
	Price func(model string, u model.Usage) (float64, bool)
	// MaxCostUSD stops the run once the replies so far have cost this
	// much. 0 means no cap.
	MaxCostUSD float64
	// Free reports a case whose reply costs exactly zero because the
	// route it is sent through is free. Price is not asked about it.
	Free func(model.Case) bool
	// MaxDuration stops the run once it has taken this long: no new case
	// starts and requests in flight are abandoned, as on an interrupt.
	// 0 means no limit.
	MaxDuration time.Duration
	// Limit names what a case's requests must share, such as its route,
	// and how many of them may be in flight at once there. A limit of 0,
	// or a nil Limit, leaves only Concurrency.
	Limit func(model.Case) (key string, n int)

	// Judge, if set, compares each answer with the captured one as it
	// arrives and stores the verdict beside it. Its cost counts towards
	// MaxCostUSD.
	Judge *judge.Judge
	// Judged names the cases that already have a verdict in this run. A
	// case in Done but not in Judged is judged from its stored answer.
	Judged map[int64]bool
	// JudgeOnly judges the stored answers and replays nothing: a case
	// that is not in Done is left as it is.
	JudgeOnly bool

	// Changed is called with each answer before it is stored, and reports
	// whether it shows that the target is no longer what the run started
	// against. Such an answer is not kept, and no further case starts.
	Changed func(ctx context.Context, c model.Case, response []byte) bool

	// Progress is called after each case, from one goroutine at a time.
	Progress func(Progress)
}

// Progress is how far a run has got.
type Progress struct {
	Done, Total, Errors int
}

// Outcome is how an execution ended.
type Outcome struct {
	Status  string         // store.RunComplete or store.RunIncomplete
	Stopped string         // why, if incomplete
	Errors  map[string]int // replay errors by kind, over the whole run
	Totals  store.Totals
}

// Execute replays the cases, stores each result as it arrives and marks
// the run finished.
//
// A case that fails is recorded with its reason and does not stop the
// others. Cancelling ctx stops the run: no new request starts, requests in
// flight are abandoned without a result, and what had completed is kept.
// The error is non-nil only when the run could not be carried out at all,
// such as when results cannot be written.
func Execute(ctx context.Context, o Options) (Outcome, error) {
	switch {
	case o.Concurrency < 1:
		return Outcome{}, fmt.Errorf("replay: concurrency must be at least 1, not %d", o.Concurrency)
	case o.RPS < 0:
		return Outcome{}, fmt.Errorf("replay: the rate limit cannot be negative (%g)", o.RPS)
	case o.MaxCostUSD < 0:
		return Outcome{}, fmt.Errorf("replay: the cost cap cannot be negative (%g)", o.MaxCostUSD)
	}

	run, cancel := context.WithCancel(ctx)
	defer cancel()
	// Results are written, and the run is closed, even when the run has
	// been cancelled: that is exactly when they are most worth keeping.
	keep := context.WithoutCancel(ctx)

	var (
		mu       sync.Mutex
		failed   error
		spent    float64
		overCap  bool
		halted   bool // the target changed under the run
		timedOut bool // the run reached its time limit
		progress = Progress{Total: len(o.Cases)}
	)
	if o.MaxDuration > 0 {
		// The limit cancels the run, as an interrupt would: a deadline on
		// the context would make abandoned requests look like timeouts.
		limit := time.AfterFunc(o.MaxDuration, func() {
			mu.Lock()
			timedOut = true
			mu.Unlock()
			cancel()
		})
		defer limit.Stop()
	}
	// One gate for each key of Limit, made as the keys are met.
	gates := map[string]chan struct{}{}
	enter := func(c model.Case) (leave func(), ok bool) {
		if o.Limit == nil {
			return func() {}, true
		}
		key, n := o.Limit(c)
		if n < 1 {
			return func() {}, true
		}
		mu.Lock()
		gate, known := gates[key]
		if !known {
			gate = make(chan struct{}, n)
			gates[key] = gate
		}
		mu.Unlock()
		select {
		case gate <- struct{}{}:
			return func() { <-gate }, true
		case <-run.Done():
			return nil, false
		}
	}
	// A case that has its answer but no verdict is judged from the stored
	// answer; it is not sent to the provider again.
	stored := map[int64]store.Result{}
	if o.Judge != nil && len(o.Done) > 0 {
		earlier, err := o.Runs.Results(keep, o.RunID)
		if err != nil {
			return Outcome{}, err
		}
		for _, res := range earlier {
			if res.Status == store.ResultOK {
				stored[res.CaseID] = res
			}
		}
	}
	type job struct {
		c      model.Case
		answer *store.Result // set when the case was replayed before
	}
	var todo []job
	for _, c := range o.Cases {
		if !o.Done[c.ID] {
			if !o.JudgeOnly {
				todo = append(todo, job{c: c})
			}
			continue
		}
		progress.Done++
		if res, ok := stored[c.ID]; ok && !o.Judged[c.ID] {
			todo = append(todo, job{c: c, answer: &res})
		}
	}

	// count records what one step cost and reports whether the run may go
	// on. It is called with mu held.
	count := func(cost *float64) {
		if cost != nil {
			spent += *cost
		}
		if o.MaxCostUSD > 0 && spent >= o.MaxCostUSD-costSlack {
			overCap = true
		}
	}
	fail := func(err error) {
		if failed == nil {
			failed = err
		}
		cancel()
	}

	jobs := make(chan job)
	var workers sync.WaitGroup
	for range o.Concurrency {
		workers.Go(func() {
			for j := range jobs {
				// The case was handed over before the reply that reached
				// the cap was counted: it is not started after all.
				mu.Lock()
				stop := overCap || halted
				mu.Unlock()
				if stop {
					continue
				}
				res := j.answer
				if res == nil {
					leave, entered := enter(j.c)
					if !entered {
						continue // the run stopped while the case waited its turn
					}
					fresh, ok := o.replay(run, j.c)
					leave()
					if !ok {
						continue // abandoned: the case stays without a result
					}
					if o.Changed != nil && fresh.Status == store.ResultOK && o.Changed(run, j.c, fresh.Response) {
						// An answer from another model is not an answer of
						// this run: the case stays without a result.
						mu.Lock()
						halted = true
						mu.Unlock()
						continue
					}
					err := o.Runs.SaveResult(keep, fresh)
					mu.Lock()
					if err != nil {
						fail(err)
						mu.Unlock()
						continue
					}
					progress.Done++
					if fresh.Status != store.ResultOK {
						progress.Errors++
					}
					count(fresh.CostUSD)
					if o.Progress != nil {
						o.Progress(progress)
					}
					mu.Unlock()
					res = &fresh
				}
				if o.Judge == nil || res.Status != store.ResultOK {
					continue
				}
				verdict, ok := o.judge(run, j.c, *res)
				if !ok {
					continue // abandoned: the answer is kept and judged on resume
				}
				err := o.Runs.SaveVerdict(keep, verdict)
				mu.Lock()
				if err != nil {
					fail(err)
				} else {
					count(verdict.JudgeCostUSD)
				}
				mu.Unlock()
			}
		})
	}

	var interval time.Duration
	if o.RPS > 0 {
		interval = time.Duration(float64(time.Second) / o.RPS)
	}
	var next time.Time
dispatch:
	for _, j := range todo {
		if interval > 0 && j.answer == nil {
			if wait := time.Until(next); wait > 0 {
				t := time.NewTimer(wait)
				select {
				case <-run.Done():
					t.Stop()
					break dispatch
				case <-t.C:
				}
			}
			next = time.Now().Add(interval)
		}
		mu.Lock()
		stop := overCap || halted
		mu.Unlock()
		if stop || run.Err() != nil {
			break
		}
		select {
		case jobs <- j:
		case <-run.Done():
			break dispatch
		}
	}
	close(jobs)
	workers.Wait()

	if failed != nil {
		_ = o.Runs.FinishRun(keep, o.RunID, store.RunIncomplete, store.Totals{Cases: len(o.Cases)})
		return Outcome{}, failed
	}

	// The store is the record: the totals are counted from it, so they
	// cover results from an earlier, interrupted execution of this run.
	results, err := o.Runs.Results(keep, o.RunID)
	if err != nil {
		return Outcome{}, err
	}
	out := Outcome{Status: store.RunComplete, Errors: map[string]int{}, Totals: store.Totals{Cases: len(o.Cases)}}
	for _, res := range results {
		if res.Status != store.ResultOK {
			out.Totals.ReplayErrors++
			out.Errors[res.ErrorKind]++
			continue
		}
		out.Totals.Replayed++
		if res.CostUSD == nil {
			out.Totals.UnknownCost++
		} else {
			out.Totals.ReplayCostUSD += *res.CostUSD
		}
	}
	verdicts, err := o.Runs.Verdicts(keep, o.RunID)
	if err != nil {
		return Outcome{}, err
	}
	for _, v := range verdicts {
		switch {
		case v.Status != store.VerdictOK:
			out.Totals.JudgeErrors++
		case v.Outcome == store.OutcomeEquivalent:
			out.Totals.Equivalent++
		case v.Outcome == store.OutcomeImproved:
			out.Totals.Improved++
		case v.Outcome == store.OutcomeRegressed:
			out.Totals.Regressed++
		}
		switch {
		case v.JudgeCostUSD != nil:
			out.Totals.JudgeCostUSD += *v.JudgeCostUSD
		case v.Status != store.VerdictOK || v.Source == store.SourceJudge:
			out.Totals.UnknownJudgeCost++ // a judge was called and has no price
		}
	}
	// Complete means nothing is owed: every case has a result and, when a
	// judge is on, every answer has a verdict or a recorded judge error.
	owed := len(o.Cases) - len(results)
	if o.Judge != nil {
		owed += out.Totals.Replayed - len(verdicts)
	}
	if owed > 0 {
		out.Status = store.RunIncomplete
		mu.Lock()
		limit := timedOut
		mu.Unlock()
		switch {
		case ctx.Err() != nil:
			out.Stopped = StoppedInterrupted
		case limit:
			out.Stopped = StoppedDuration
		case halted:
			out.Stopped = StoppedServedChanged
		case overCap:
			out.Stopped = StoppedBudget
		}
	}
	if err := o.Runs.FinishRun(keep, o.RunID, out.Status, out.Totals); err != nil {
		return Outcome{}, err
	}
	return out, nil
}

// replay sends one case and describes what came back. ok is false when
// the request was abandoned because the run was cancelled: that is not a
// result, and the case can be replayed when the run is resumed.
func (o Options) replay(ctx context.Context, c model.Case) (res store.Result, ok bool) {
	res = store.Result{RunID: o.RunID, CaseID: c.ID}
	fail := func(kind, msg string) (store.Result, bool) {
		res.Status, res.ErrorKind, res.Error = store.ResultReplayError, kind, msg
		return res, true
	}

	prepared, err := Prepare(o.Adapters, o.Caps, c, o.Override, o.Compat)
	body := prepared.Body
	res.Adapted = prepared.Adapted
	switch {
	case errors.Is(err, model.ErrPatchNoMatch):
		return fail(KindPatchNoMatch, err.Error())
	case errors.Is(err, adapter.ErrUntranslatable):
		return fail(KindUntranslatable, err.Error())
	case err != nil:
		return fail(KindBuild, err.Error())
	case len(prepared.Issues) > 0:
		// The pre-flight check leaves such a case out of the run. This is
		// for a run whose model table changed between start and resume.
		reasons := make([]string, len(prepared.Issues))
		for i, issue := range prepared.Issues {
			reasons[i] = issue.Reason
		}
		return fail(KindIncompatible, "not sent: the request "+strings.Join(reasons, "; "))
	}
	ad, _ := o.Adapters.ByName(c.Provider)

	req := provider.Request{Provider: c.Provider, Endpoint: c.Endpoint, Headers: c.Headers, Override: o.Headers, Body: body}
	if o.Target != nil {
		req.Target = o.Target(c)
	}
	resp, err := o.Client.Do(ctx, req)
	if err != nil {
		var pe *provider.Error
		if !errors.As(err, &pe) {
			return fail(string(provider.KindNetwork), err.Error())
		}
		if pe.Kind == provider.KindCancelled {
			return res, false
		}
		if pe.Kind == provider.KindRejected && slices.Contains(c.Canonical.ProviderFeatures, model.FeatureExternalReference) {
			return fail(KindExternalReference, "the case points at a file or a container held by the provider, which is gone or belongs to another account: "+pe.Error())
		}
		return fail(string(pe.Kind), pe.Error())
	}
	res.LatencyMs = resp.Latency.Milliseconds()

	answer, usage, err := ad.ParseResponse(resp.Body)
	if err != nil {
		return fail(KindBadResponse, "the provider's reply could not be read: "+err.Error())
	}
	res.Status, res.Response, res.Usage, res.Timings = store.ResultOK, resp.Body, usage, answer.Timings
	if o.Free != nil && o.Free(c) {
		zero := 0.0
		res.CostUSD, res.Free = &zero, true
		return res, true
	}
	if o.Price != nil {
		if cost, known := o.Price(ReplayModel(c, o.Override), usage); known {
			res.CostUSD = &cost
		}
	}
	return res, true
}

// ReplayModel is the model a case is replayed on: the override's, or else
// the one it was captured with.
func ReplayModel(c model.Case, o model.Override) string {
	if o.Model != nil {
		return *o.Model
	}
	return c.Model
}

// Estimated is what a replay is expected to use, worked out before it is
// run from what the cases used when they were captured.
type Estimated struct {
	Cases                     int
	InputTokens, OutputTokens int64
	// CostUSD covers the Priced cases only. The rest are in Unknown, by
	// model: their cost is not known, which is not the same as nothing.
	CostUSD float64
	Priced  int
	// Free counts the cases, among Priced, that cost nothing because
	// their route is free.
	Free    int
	Unknown map[string]int
	// NoUsage counts the cases, among Unknown, whose captured response
	// carried no token counts: their size cannot be estimated at all.
	NoUsage int
}

// Estimate sizes a replay without sending anything. It assumes each
// request reads as many tokens as it did when captured, none of them from
// a cache, and writes as many as it did then. A changed prompt or model
// will move the real figure; this is an order of magnitude, not a quote.
func Estimate(cases []model.Case, o model.Override, price func(string, model.Usage) (float64, bool)) Estimated {
	return EstimateWith(cases, o, price, nil)
}

// EstimateWith is Estimate where some cases go through a free route:
// those cost exactly zero whatever their model, even when their token
// counts are unknown, and price is not asked about them.
func EstimateWith(cases []model.Case, o model.Override, price func(string, model.Usage) (float64, bool), free func(model.Case) bool) Estimated {
	est := Estimated{Cases: len(cases), Unknown: map[string]int{}}
	for _, c := range cases {
		if free != nil && free(c) {
			est.Priced++
			est.Free++
			if !c.Usage.Unknown {
				est.InputTokens += c.Usage.InputTokens + c.Usage.CacheReadTokens + c.Usage.CacheWriteTokens
				est.OutputTokens += c.Usage.OutputTokens
			}
			continue
		}
		if c.Usage.Unknown {
			est.Unknown[ReplayModel(c, o)]++
			est.NoUsage++
			continue
		}
		u := model.Usage{
			InputTokens:  c.Usage.InputTokens + c.Usage.CacheReadTokens + c.Usage.CacheWriteTokens,
			OutputTokens: c.Usage.OutputTokens,
		}
		est.InputTokens += u.InputTokens
		est.OutputTokens += u.OutputTokens
		name := ReplayModel(c, o)
		if price != nil {
			if cost, ok := price(name, u); ok {
				est.CostUSD += cost
				est.Priced++
				continue
			}
		}
		est.Unknown[name]++
	}
	return est
}

// judge compares a case's new answer with the captured one. ok is false
// when the comparison was abandoned because the run was cancelled.
func (o Options) judge(ctx context.Context, c model.Case, res store.Result) (v store.Verdict, ok bool) {
	v = store.Verdict{RunID: o.RunID, CaseID: c.ID, Status: store.VerdictJudgeError}
	zero := 0.0
	ad, found := o.Adapters.ByName(c.Provider)
	if !found {
		v.Reason, v.JudgeCostUSD = fmt.Sprintf("no adapter for provider %q", c.Provider), &zero
		return v, true
	}
	answer, _, err := ad.ParseResponse(res.Response)
	if err != nil {
		v.Reason, v.JudgeCostUSD = "the stored answer could not be read: "+err.Error(), &zero
		return v, true
	}
	got, err := o.Judge.Compare(ctx, judge.Input{Request: c.Canonical, Original: c.Output, New: answer})
	if err != nil {
		return v, false
	}
	v.Status, v.Outcome, v.Score, v.Reason = got.Status, got.Outcome, got.Score, got.Reason
	v.Source, v.Inconsistent, v.Votes, v.Raw = got.Source, got.Inconsistent, got.Votes, got.Raw
	if got.Status != store.VerdictOK {
		v.Reason = got.Error
	}
	// No cost is recorded where no call was made; nil then means there
	// was nothing to price. Where calls were made, nil means unknown.
	if got.Calls > 0 && got.CostKnown {
		v.JudgeCostUSD = &got.CostUSD
	} else if got.Calls == 0 && got.Status != store.VerdictOK {
		v.JudgeCostUSD = &zero
	}
	return v, true
}
