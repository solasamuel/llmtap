package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/solasamuel/llmtap/internal/exit"
	"github.com/solasamuel/llmtap/internal/judge"
	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/provider"
	"github.com/solasamuel/llmtap/internal/route"
	"github.com/solasamuel/llmtap/internal/store"
)

// judgeUse is a judge as a run uses it: who it is, where it is reached,
// what its calls cost and how much it is shown.
type judgeUse struct {
	model judge.Model
	// route and target are set for a judge on a configured route.
	route  *route.Route
	target *provider.Target
	price  func(name string, u model.Usage) (float64, bool)
	limits judge.Limits
	// served is what the judge's route was found to be serving, and
	// context the size of its context; nil and 0 when it cannot say.
	served  *model.ServedModel
	context int
	// identity names the judge in calibration records: provider:model,
	// or the route with what it serves.
	identity string
}

// judgeRoute finds the configured route of a judge on a route.
func (a *app) judgeRoute(jm judge.Model) (*route.Route, error) {
	if jm.Route == "" {
		return nil, nil
	}
	table := a.cfg.RouteTable()
	if table == nil || table.Implicit() {
		return nil, exit.Usagef("judge %s: there is no route named %q: the configuration declares no routes", jm, jm.Route)
	}
	r, ok := table.ByName(jm.Route)
	if !ok {
		return nil, exit.Usagef("judge %s: there is no route named %q; the configured routes are %s", jm, jm.Route, strings.Join(table.Names(), ", "))
	}
	return &r, nil
}

// judgePrice prices a judge's calls. A judge on a route is priced as
// that route's traffic is: a free route costs exactly zero.
func (a *app) judgePrice(jm *judge.Model) func(string, model.Usage) (float64, bool) {
	if jm == nil || jm.Route == "" {
		return a.prices().Cost
	}
	routed, name := a.routed(), jm.Route
	return func(model string, u model.Usage) (float64, bool) {
		usd, known, _ := routed.Cost(name, "", model, u)
		return usd, known
	}
}

// keyJudge is the judge as far as a provider's own credential goes: nil
// when there is no judge, or when its route supplies the credential or
// needs none.
func (a *app) keyJudge(jm *judge.Model) (*judge.Model, error) {
	if jm == nil {
		return nil, nil
	}
	r, err := a.judgeRoute(*jm)
	if err != nil || (r != nil && r.Auth.Mode != route.AuthProvider) {
		return nil, err
	}
	return jm, nil
}

// judging works out how a judge is reached and priced. It sends nothing.
func (a *app) judging(jm judge.Model) (*judgeUse, error) {
	jd := &judgeUse{model: jm, price: a.judgePrice(&jm), limits: judge.ScaleLimits(a.cfg.Judge.BudgetTokens), identity: jm.String()}
	r, err := a.judgeRoute(jm)
	if err != nil || r == nil {
		return jd, err
	}
	jd.route = r
	jd.target = &provider.Target{BaseURL: r.Upstream, Timeout: r.Timeout}
	switch r.Auth.Mode {
	case route.AuthNone:
		jd.target.NoAuth = true
	case route.AuthEnv:
		if jd.target.Key, _ = a.env(r.Auth.Env); jd.target.Key == "" {
			return nil, exit.Usagef("%s is not set: the judge's route %q takes its credential from it (auth: %s)", r.Auth.Env, r.Name, r.Auth)
		}
	}
	return jd, nil
}

// settle asks a judge's llama-server what it is serving and how large its
// context is, and refuses a run whose largest judge prompt cannot fit it
// with room for the verdict. It is called before the first judge call.
func (a *app) settle(ctx context.Context, jd *judgeUse, inputs []judge.Input) error {
	if jd.route == nil || !jd.route.LlamaServer() {
		return nil
	}
	p := a.probeOf(ctx, *jd.route)
	if current := p.watcher.Current(); current != nil {
		jd.served = current
		jd.identity = judgeIdentity(jd.model, current)
	}
	jd.context = p.contextSize()
	largest := judge.LargestPrompt(inputs, jd.limits)
	if err := judge.CheckContext(largest, jd.context); err != nil {
		hint := "Set judge.budget_tokens to scale the judge prompt down, for example to " + fmt.Sprint(max(jd.context-judge.VerdictRoom-fixedPromptTokens(), 1)/100*100)
		if a.cfg.Judge.BudgetTokens > 0 {
			hint = fmt.Sprintf("judge.budget_tokens is %d: lower it", a.cfg.Judge.BudgetTokens)
		}
		return exit.Usagef("%v. %s. Nothing was sent", err, hint)
	}
	return nil
}

// fixedPromptTokens is the part of a judge prompt that no budget
// shrinks: the instructions and the section tags.
func fixedPromptTokens() int { return judge.LargestPrompt([]judge.Input{{}}, judge.DefaultLimits) }

// judgeIdentity names a judge on a route together with what the route is
// serving: another model behind the same route is another judge. The
// text came from a server, so it is defanged.
func judgeIdentity(jm judge.Model, served *model.ServedModel) string {
	if served == nil {
		return jm.String()
	}
	id := jm.String() + " serving " + served.String()
	if h := served.ChatTemplateSHA256; len(h) >= 12 {
		id += ", template " + h[:12]
	}
	if h := served.GGUFSHA256; len(h) >= 12 {
		id += ", sha256 " + h[:12]
	}
	return defang(id)
}

// build makes the judge that asks.
func (jd *judgeUse) build(a *app, client *provider.Client) *judge.Judge {
	return &judge.Judge{Client: client, Adapters: adapters(), Model: jd.model, Target: jd.target,
		PinTemperature: a.cfg.Judge.TemperatureZero, Votes: a.cfg.Judge.Votes, Limits: jd.limits, Price: jd.price}
}

// judgeInputs are the comparisons a run will put to its judge, as far as
// they can be known: with the stored answer where there is one, and
// otherwise with an answer as long as the captured one.
func judgeInputs(cases []model.Case, answers map[int64]model.Output) []judge.Input {
	inputs := make([]judge.Input, 0, len(cases))
	for _, c := range cases {
		in := judge.Input{Request: c.Canonical, Original: c.Output, New: c.Output}
		if answer, ok := answers[c.ID]; ok {
			in.New = answer
		}
		inputs = append(inputs, in)
	}
	return inputs
}

// sameRouteWarning is the same-model warning for a judge on a route: the
// cases replayed through that route are judged by the model that
// answered them. served says whether the route is still serving what the
// run was replayed against; nil means it is, or that nobody can tell.
func (a *app) sameRouteWarning(jm judge.Model, cases []model.Case, other func() bool) string {
	same := 0
	for _, c := range cases {
		if r, ok := a.replayRoute(c); ok && r.Name == jm.Route {
			same++
		}
	}
	if same == 0 || (other != nil && other()) {
		return ""
	}
	return fmt.Sprintf("the judge (%s) is the model under test for %d of the %s: they are replayed through the route that judges them. A model tends to favour its own output; llmtap judge RUN_ID can judge a stored run after another model is loaded",
		jm, same, plural(len(cases), "case"))
}

// judgeStanding says what is known about how good a judge on a route is:
// the agreement of its last judge-check, or that it was never measured.
// Under --strict-judge it refuses a judge that was never measured, one
// that agreed on fewer pairs than judge.min_agreement, and one that is
// the model under test. The notes it returns belong in the run's report.
func (a *app) judgeStanding(ctx context.Context, runs *store.Runs, jd *judgeUse, strict bool, sameModel string) ([]string, error) {
	if jd.route == nil {
		return nil, nil
	}
	var notes, refusals []string
	cal, err := runs.LatestCalibration(ctx, store.CalibrationJudgeCheck, jd.identity, judge.PromptHash())
	switch {
	case errors.Is(err, store.ErrNotFound):
		notes = append(notes, fmt.Sprintf("the judge (%s) was never measured: llmtap judge-check --judge-model %s says how often it agrees with labelled pairs", jd.identity, jd.model))
		refusals = append(refusals, fmt.Sprintf("the judge (%s) was never measured by llmtap judge-check", jd.identity))
	case err != nil:
		return nil, err
	default:
		notes = append(notes, fmt.Sprintf("the judge (%s) has a judge-check agreement of %d/%d, measured on %s", jd.identity, cal.Agreement, cal.N, cal.CreatedAt.Format("2006-01-02")))
		if cal.Agreement < a.cfg.Judge.MinAgreement {
			refusals = append(refusals, fmt.Sprintf("the judge (%s) agreed on %d of %d labelled pairs in its last judge-check, and judge.min_agreement requires %d",
				jd.identity, cal.Agreement, cal.N, a.cfg.Judge.MinAgreement))
		}
	}
	if sameModel != "" {
		notes = append(notes, sameModel)
		refusals = append(refusals, sameModel)
		a.log.Warn("the judge is the same model as the one under test", "judge", jd.identity)
	}
	if strict && len(refusals) > 0 {
		return nil, exit.Usagef("%s (refused by --strict-judge). Nothing was sent", strings.Join(refusals, "; "))
	}
	return notes, nil
}
