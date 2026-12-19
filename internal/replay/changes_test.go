package replay

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/solasamuel/llmtap/internal/model"
)

// TC-094: the summary of how a replay differs from what was captured
// lists exactly the changes, counted over the cases (AC6.3.3).
func TestParamChanges(t *testing.T) {
	g := goldenWith(t,
		spec{user: "one", extra: map[string]any{"temperature": 0.7, "top_p": 0.9}},
		spec{user: "two", extra: map[string]any{"temperature": 0.7}},
		spec{user: "three", extra: map[string]any{"temperature": 0}},
		spec{user: "four", model: "claude-b", stream: true},
	)
	cases, err := Select(ctx, g, Selection{})
	if err != nil {
		t.Fatal(err)
	}

	got := ParamChanges(cases, model.Override{Params: map[string]any{"temperature": json.Number("0"), "top_p": nil}})
	want := []ParamChange{
		{Name: "stream", From: "true", To: "false", Cases: 1},
		{Name: "temperature", From: "0.7", To: "0", Cases: 2},
		{Name: "temperature", From: Unset, To: "0", Cases: 1},
		{Name: "top_p", From: "0.9", To: Unset, Cases: 1},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("changes:\n got %+v\nwant %+v", got, want)
	}

	// A model override is a change only where the model differs, and a
	// value written another way is not a change at all.
	got = ParamChanges(cases[:3], model.Override{Model: ptr("claude-b"), Params: map[string]any{"temperature": json.Number("0.70"), "max_tokens": json.Number("256")}})
	want = []ParamChange{
		{Name: "model", From: "claude-a", To: "claude-b", Cases: 3},
		{Name: "temperature", From: "0", To: "0.70", Cases: 1},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("changes:\n got %+v\nwant %+v", got, want)
	}
	if got := ParamChanges(cases[3:], model.Override{Model: ptr("claude-b")}); len(got) != 1 || got[0].Name != "stream" {
		t.Errorf("same model: %+v", got)
	}

	// Structured values are shown as JSON, and long ones are cut.
	got = ParamChanges(cases[:1], model.Override{Params: map[string]any{"stop": []any{"END", "STOP"}, "metadata": map[string]any{"note": string(make([]byte, 200))}}})
	if len(got) != 2 || got[1].Name != "stop" || got[1].To != `["END","STOP"]` || got[1].From != Unset || len(got[0].To) > 70 {
		t.Errorf("structured: %+v", got)
	}
	if got := ParamChanges(cases[:3], model.Override{}); len(got) != 0 {
		t.Errorf("a baseline replay of cases that were not streams changes nothing, got %+v", got)
	}
}

// TC-093: --temperature-zero pins the temperature, and an explicit
// --param temperature wins over it (AC6.3.2).
func TestTemperatureZeroInTheRequests(t *testing.T) {
	for _, tt := range []struct {
		params []string
		want   string
	}{
		{nil, "0"},
		{[]string{"temperature=0.7"}, "0.7"},
	} {
		r := newRig(t, spec{user: "one", extra: map[string]any{"temperature": 1}}, spec{user: "two"})
		o, err := BuildOverride(Flags{TemperatureZero: true, Params: tt.params})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Execute(ctx, r.options(o)); err != nil {
			t.Fatal(err)
		}
		reqs := r.up.Requests()
		if len(reqs) != 2 {
			t.Fatalf("%d requests", len(reqs))
		}
		for _, req := range reqs {
			var body struct{ Temperature json.Number }
			if err := json.Unmarshal(req.Body, &body); err != nil || string(body.Temperature) != tt.want {
				t.Errorf("params %v: temperature %q in %s, want %s", tt.params, body.Temperature, req.Body, tt.want)
			}
		}
	}
}
