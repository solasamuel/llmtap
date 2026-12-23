package store

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/redact"
)

func servedA() model.ServedModel {
	size, params := int64(2813000000), int64(4022468096)
	return model.ServedModel{ServedName: "qwen3.5-4b", FileBase: "q4.gguf", FileSize: &size, NParams: &params, Build: "b13556-07fd344e1", ChatTemplateSHA256: strings.Repeat("a", 64)}
}

func servedB() model.ServedModel {
	return model.ServedModel{ServedName: "qwen3.5-4b", FileBase: "q8.gguf", Build: "b13556-07fd344e1", ChatTemplateSHA256: strings.Repeat("a", 64)}
}

func servedCase(t *testing.T, e *redact.Engine, question string, id *model.ServedModel) redact.Redacted {
	t.Helper()
	req := strings.Replace(llamaReq, "write to someone@example.com", question, 1)
	return redactRaw(t, e, "openai", "/v1/chat/completions", []byte(req), []byte(llamaUntimed), func(c *model.Case) { c.ServedModel = id })
}

// AC14.3.3, the store's half: a case points at the identity it was
// captured under; one identity is one row however many cases share it,
// unknown size included; a case without one stores NULL. The identities
// are listed with their case counts and survive export and import.
func TestCasesKeepTheirServedIdentity(t *testing.T) {
	g, e := newGolden(t), testEngine(t)
	a, b := servedA(), servedB()
	batch := []redact.Redacted{
		servedCase(t, e, "one", &a), servedCase(t, e, "two", &a),
		servedCase(t, e, "three", &b), servedCase(t, e, "four", &b), servedCase(t, e, "five", &b),
		servedCase(t, e, "six", nil),
	}
	if _, err := g.SaveCases(ctx, batch[:3], SaveOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.SaveCases(ctx, batch[3:], SaveOptions{}); err != nil {
		t.Fatal(err)
	}
	cases, err := g.Cases(ctx, Filter{})
	if err != nil || len(cases) != 6 {
		t.Fatalf("%d cases, %v", len(cases), err)
	}
	for i, want := range []*model.ServedModel{&a, &a, &b, &b, &b, nil} {
		got := cases[i].ServedModel
		if (got == nil) != (want == nil) || (want != nil && !got.Equal(*want)) {
			t.Errorf("case %d: identity %+v, want %+v", cases[i].ID, got, want)
		}
	}
	if n := count(t, g, "served_model IS NULL"); n != 1 {
		t.Errorf("%d cases with no identity, want 1", n)
	}
	served, err := g.ServedModels(ctx)
	if err != nil || len(served) != 2 {
		t.Fatalf("%d identities, %v: want 2", len(served), err)
	}
	if !served[0].Identity.Equal(a) || served[0].Cases != 2 || !served[1].Identity.Equal(b) || served[1].Cases != 3 {
		t.Errorf("identities with counts: %+v", served)
	}

	var exported bytes.Buffer
	if _, err := g.Export(ctx, &exported); err != nil {
		t.Fatal(err)
	}
	if strings.Count(exported.String(), `"served_model":{`) != 5 {
		t.Errorf("export lines with an identity:\n%s", exported.String())
	}
	other := newGolden(t)
	var again []redact.Redacted
	for _, c := range cases {
		c.ID = 0
		r, err := e.Apply(c)
		if err != nil {
			t.Fatal(err)
		}
		again = append(again, r)
	}
	if _, err := other.ImportCases(ctx, again); err != nil {
		t.Fatal(err)
	}
	imported, err := other.ServedModels(ctx)
	if err != nil || len(imported) != 2 || imported[0].Cases+imported[1].Cases != 5 {
		t.Errorf("after import: %+v, %v", imported, err)
	}
}

// AC14.3.1: what the store file holds of an identity never includes a
// directory, because the identity has no field for one.
func TestStoreFileHoldsNoModelDirectory(t *testing.T) {
	g, e := newGolden(t), testEngine(t)
	a := servedA()
	if _, err := g.SaveCases(ctx, []redact.Redacted{servedCase(t, e, "one", &a)}, SaveOptions{}); err != nil {
		t.Fatal(err)
	}
	path := g.Path()
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(data, []byte("q4.gguf")) || bytes.Contains(data, []byte("/models/")) {
		t.Errorf("the store must hold the base name and no directory")
	}
}

// AC14.3.3, AC14.3.4: a run keeps the identity of its replay target, and
// the identity the server changed to if it changed during the run.
func TestRunKeepsItsTargetIdentity(t *testing.T) {
	r := newRuns(t)
	a, b := servedA(), servedB()
	in := sampleRun()
	in.Override.ExpectServed = "q4.gguf"
	in.TargetIdentity = &a
	run, err := r.CreateRun(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := r.CreateRun(ctx, sampleRun())
	if err != nil {
		t.Fatal(err)
	}
	if err := r.ServedChanged(ctx, run.ID, &b); err != nil {
		t.Fatal(err)
	}
	got, err := r.Run(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.TargetIdentity == nil || !got.TargetIdentity.Equal(a) || got.ChangedIdentity == nil || !got.ChangedIdentity.Equal(b) || got.Override.ExpectServed != "q4.gguf" {
		t.Errorf("run read back with target %+v, changed %+v, override %+v", got.TargetIdentity, got.ChangedIdentity, got.Override)
	}
	if got, err := r.Run(ctx, plain.ID); err != nil || got.TargetIdentity != nil || got.ChangedIdentity != nil {
		t.Errorf("a run with no llama-server target: %+v, %v", got.TargetIdentity, err)
	}
}

// AC14.4.5: the order a run's cases are dispatched in is stored with it.
// AC14.4.1: a result says when it cost nothing because its route is free.
func TestRunKeepsItsDispatchOrderAndFreeResults(t *testing.T) {
	r := newRuns(t)
	in := sampleRun()
	in.DispatchOrder = "prefix"
	run, err := r.CreateRun(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := r.CreateRun(ctx, sampleRun())
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := r.Run(ctx, run.ID); got.DispatchOrder != "prefix" {
		t.Errorf("order %q, want prefix", got.DispatchOrder)
	}
	if got, _ := r.Run(ctx, plain.ID); got.DispatchOrder != "default" {
		t.Errorf("order %q, want default when none was given", got.DispatchOrder)
	}
	zero := 0.0
	free, paid := sampleResult(run.ID, 1), sampleResult(run.ID, 2)
	free.CostUSD, free.Free = &zero, true
	for _, res := range []Result{free, paid} {
		if err := r.SaveResult(ctx, res); err != nil {
			t.Fatal(err)
		}
	}
	results, err := r.Results(ctx, run.ID)
	if err != nil || len(results) != 2 || !results[0].Free || results[0].CostUSD == nil || *results[0].CostUSD != 0 || results[1].Free {
		t.Errorf("results %+v, %v", results, err)
	}
}

// AC14.4.4: the stored timings are listed by the served identity they
// were measured under.
func TestStoredTimingsByServedIdentity(t *testing.T) {
	g, e := newGolden(t), testEngine(t)
	a, b := servedA(), servedB()
	timedCase := func(question string, id *model.ServedModel, timed bool) redact.Redacted {
		req := strings.Replace(llamaReq, "write to someone@example.com", question, 1)
		resp := llamaUntimed
		if timed {
			resp = llamaTimed
		}
		return redactRaw(t, e, "openai", "/v1/chat/completions", []byte(req), []byte(resp), func(c *model.Case) { c.ServedModel = id })
	}
	if _, err := g.SaveCases(ctx, []redact.Redacted{
		timedCase("one", &a, true), timedCase("two", &a, true), timedCase("three", &a, false),
		timedCase("four", &b, false), timedCase("five", nil, true),
	}, SaveOptions{}); err != nil {
		t.Fatal(err)
	}
	got, err := g.ServedTimings(ctx)
	if err != nil || len(got) != 1 {
		t.Fatalf("%d identities with timings, %v: want 1", len(got), err)
	}
	if !got[0].Identity.Equal(a) || len(got[0].Timings) != 2 || got[0].Timings[0].PromptN != 16 || got[0].Timings[0].PredictedMs != 1200 {
		t.Errorf("timings %+v", got[0])
	}
}
