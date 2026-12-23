package report

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/store"
)

// timed gives every case of the fixture captured timings, and every
// answer timings at half the speed.
func timed(in Input) Input {
	for i := range in.Cases {
		in.Cases[i].Timings = &model.Timings{PromptN: 400, PromptMs: 1000, PredictedN: 40, PredictedMs: 1000, CacheN: 100}
	}
	for i := range in.Results {
		if in.Results[i].Status == store.ResultOK {
			in.Results[i].Timings = &model.Timings{PromptN: 400, PromptMs: 2000, PredictedN: 40, PredictedMs: 2000}
		}
	}
	return in
}

// TC-255: the report sets the captured throughput beside the replayed
// throughput with their ratio, in the terminal, in Markdown and as a
// `throughput` object in JSON; the comparison covers the cases the run
// has an answer for (AC14.5.2).
func TestReportComparesThroughput(t *testing.T) {
	r := Build(timed(fixture()))
	th := r.Throughput
	if th == nil || th.Captured == nil || th.Replayed == nil || th.PrefillRatio == nil || th.DecodeRatio == nil {
		t.Fatalf("throughput %+v", th)
	}
	// Eight of the ten cases have an answer.
	if th.Captured.Timed != 8 || th.Replayed.Timed != 8 || th.Captured.PrefillP50 != 400 || th.Replayed.PrefillP50 != 200 ||
		th.Captured.DecodeP50 != 40 || th.Replayed.DecodeP50 != 20 || *th.PrefillRatio != 0.5 || *th.DecodeRatio != 0.5 {
		t.Errorf("throughput: captured %+v, replayed %+v", th.Captured, th.Replayed)
	}
	text := render(r, TextOptions{})
	var md strings.Builder
	Markdown(&md, r)
	// Markdown starts each line with a capital.
	for name, out := range map[string]string{"text": text, "markdown": strings.ToLower(md.String())} {
		for _, want := range []string{"throughput, captured", "throughput, replayed", "prefill 400", "prefill 200", "decode 40", "decode 20", "0.50x", "20% of prompt tokens"} {
			if !strings.Contains(out, want) {
				t.Errorf("%s report does not print %q:\n%s", name, want, out)
			}
		}
	}
	doc, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		Throughput struct {
			Captured, Replayed map[string]any
			PrefillRatio       float64 `json:"prefill_ratio"`
			DecodeRatio        float64 `json:"decode_ratio"`
		} `json:"throughput"`
	}
	if err := json.Unmarshal(doc, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.Throughput.Captured["prefill_tps_p50"] != 400.0 || parsed.Throughput.Replayed["decode_tps_p50"] != 20.0 || parsed.Throughput.PrefillRatio != 0.5 || parsed.Throughput.DecodeRatio != 0.5 {
		t.Errorf("JSON throughput: %s", doc)
	}

	// Without timings the report says nothing about throughput.
	plain := Build(fixture())
	doc, _ = json.Marshal(plain)
	if plain.Throughput != nil || strings.Contains(render(plain, TextOptions{}), "throughput") || strings.Contains(string(doc), "throughput") {
		t.Error("a run with no timings mentions throughput")
	}
}

// TC-255: no exit code depends on throughput. Over the gate's truth
// table the gate of a run is the same with timings as without them,
// however much slower the replay was (AC14.5.2).
func TestThroughputNeverChangesTheGate(t *testing.T) {
	table := map[string]func(*Input){
		"as the fixture: regressions and a failed replay": func(*Input) {},
		"all equivalent": func(in *Input) {
			in.Run.Status = store.RunComplete
			in.Results, in.Verdicts = nil, nil
			for _, id := range in.Run.CaseIDs {
				in.Results = append(in.Results, store.Result{CaseID: id, Status: store.ResultOK, LatencyMs: 10})
				in.Verdicts = append(in.Verdicts, store.Verdict{CaseID: id, Status: store.VerdictOK, Outcome: store.OutcomeEquivalent, Score: 1, Source: store.SourceJudge})
			}
		},
		"one regression": func(in *Input) {
			in.Run.Status = store.RunComplete
			in.Results, in.Verdicts = nil, nil
			for _, id := range in.Run.CaseIDs {
				in.Results = append(in.Results, store.Result{CaseID: id, Status: store.ResultOK, LatencyMs: 10})
				in.Verdicts = append(in.Verdicts, store.Verdict{CaseID: id, Status: store.VerdictOK, Outcome: store.OutcomeEquivalent, Score: 1, Source: store.SourceJudge})
			}
			in.Verdicts[0].Outcome, in.Verdicts[0].Score = store.OutcomeRegressed, 0.2
		},
		"a judge error": func(in *Input) {
			in.Run.Status = store.RunComplete
			in.Results, in.Verdicts = nil, nil
			for _, id := range in.Run.CaseIDs {
				in.Results = append(in.Results, store.Result{CaseID: id, Status: store.ResultOK, LatencyMs: 10})
				in.Verdicts = append(in.Verdicts, store.Verdict{CaseID: id, Status: store.VerdictOK, Outcome: store.OutcomeEquivalent, Score: 1, Source: store.SourceJudge})
			}
			in.Verdicts[3] = store.Verdict{CaseID: in.Run.CaseIDs[3], Status: store.VerdictJudgeError, Reason: "refused"}
		},
		"not judged": func(in *Input) {
			in.Run.Status, in.Run.JudgeModel, in.Verdicts = store.RunComplete, "", nil
			in.Results = nil
			for _, id := range in.Run.CaseIDs {
				in.Results = append(in.Results, store.Result{CaseID: id, Status: store.ResultOK, LatencyMs: 10})
			}
		},
	}
	exits := map[int]bool{}
	for name, change := range table {
		without := fixture()
		change(&without)
		with := fixture()
		change(&with)
		with = timed(with)
		a, b := Build(without), Build(with)
		if b.Throughput == nil || a.Throughput != nil {
			t.Fatalf("%s: throughput present %v without timings, %v with", name, a.Throughput != nil, b.Throughput != nil)
		}
		if !reflect.DeepEqual(a.Gate, b.Gate) || !reflect.DeepEqual(a.Counts, b.Counts) {
			t.Errorf("%s: the gate changed with throughput:\n%+v\n%+v", name, a.Gate, b.Gate)
		}
		exits[a.Gate.Exit] = true
	}
	if len(exits) < 3 {
		t.Errorf("the table reached only the exit codes %v", exits)
	}
}
