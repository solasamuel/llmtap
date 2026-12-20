package capability

import (
	"encoding/json"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

func no() *bool  { f := false; return &f }
func yes() *bool { t := true; return &t }

// TC-161: a listed model returns its row, an unlisted one is unknown and
// treated as accepting everything, and the configuration wins (AC11.3.1).
func TestLookupAndOverride(t *testing.T) {
	if !regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`).MatchString(AsOf) {
		t.Errorf("AsOf = %q, want the day the table was checked", AsOf)
	}
	table := Default()
	for name, want := range map[string]Caps{
		"claude-opus-5-5":           {ThinkingAdaptive: true},
		"claude-fable-5-2":          {ThinkingAdaptive: true},
		"claude-sonnet-5-5":         {ThinkingAdaptive: true},
		"claude-opus-5":             {ThinkingAdaptive: true, ThinkingDisabled: true, ForcedToolChoice: true},
		"claude-opus-4-8":           {ThinkingAdaptive: true, ThinkingDisabled: true, ForcedToolChoice: true},
		"claude-sonnet-5":           {ThinkingAdaptive: true, ThinkingDisabled: true, ForcedToolChoice: true},
		"claude-haiku-5-5":          {ThinkingAdaptive: true, ThinkingDisabled: true, ForcedToolChoice: true},
		"claude-sonnet-4-6":         {Sampling: true, ThinkingBudget: true, ThinkingAdaptive: true, ThinkingDisabled: true, ForcedToolChoice: true},
		"claude-haiku-4-5":          {Sampling: true, ThinkingBudget: true, ThinkingDisabled: true, ForcedToolChoice: true, Prefill: true},
		"claude-haiku-4-5-20251001": {Sampling: true, ThinkingBudget: true, ThinkingDisabled: true, ForcedToolChoice: true, Prefill: true},
	} {
		got, known := table.Lookup(name)
		if !known || got != want {
			t.Errorf("%s: %+v (known %v), want %+v", name, got, known, want)
		}
	}
	for _, name := range []string{"claude-next-9", "gpt-4o", "", "claude-opus-5-5-preview"} {
		got, known := table.Lookup(name)
		if known || got != Permissive {
			t.Errorf("%q: %+v (known %v), want unknown and permissive", name, got, known)
		}
	}
	// An override changes the fields it names and keeps the rest of the row;
	// for an unlisted model the rest is permissive.
	over := table.With(map[string]Override{
		"claude-opus-5-5": {Sampling: yes()},
		"claude-next-9":   {Prefill: no(), ForcedToolChoice: no()},
	})
	if got, known := over.Lookup("claude-opus-5-5"); !known || got != (Caps{Sampling: true, ThinkingAdaptive: true}) {
		t.Errorf("overridden row: %+v", got)
	}
	want := Permissive
	want.Prefill, want.ForcedToolChoice = false, false
	if got, known := over.Lookup("claude-next-9"); !known || got != want {
		t.Errorf("added row: %+v (known %v)", got, known)
	}
	if got, _ := table.Lookup("claude-opus-5-5"); got.Sampling {
		t.Error("With changed the table it was called on")
	}
}

func codes(issues []Issue) string {
	var out []string
	for _, i := range issues {
		out = append(out, i.Code)
	}
	return strings.Join(out, ",")
}

const base = `"model":"m","max_tokens":64,"messages":[{"role":"user","content":"hi"}]`

// AC11.3.3: a request is checked against what the model accepts.
func TestCheck(t *testing.T) {
	strict := Caps{ThinkingAdaptive: true} // a current model
	old := Caps{Sampling: true, ThinkingBudget: true, ThinkingDisabled: true, ForcedToolChoice: true, Prefill: true}
	for name, tc := range map[string]struct {
		caps Caps
		req  string
		want string
	}{
		"plain":                {strict, `{` + base + `}`, ""},
		"temperature":          {strict, `{` + base + `,"temperature":0.2}`, "sampling"},
		"top_p and top_k":      {strict, `{` + base + `,"top_p":0.9,"top_k":40}`, "sampling"},
		"budget":               {strict, `{` + base + `,"thinking":{"type":"enabled","budget_tokens":4096}}`, "thinking_budget"},
		"adaptive is fine":     {strict, `{` + base + `,"thinking":{"type":"adaptive"}}`, ""},
		"disabled":             {strict, `{` + base + `,"thinking":{"type":"disabled"}}`, "thinking_disabled"},
		"forced any":           {strict, `{` + base + `,"tool_choice":{"type":"any"}}`, "forced_tool_choice"},
		"forced tool":          {strict, `{` + base + `,"tool_choice":{"type":"tool","name":"get_order"}}`, "forced_tool_choice"},
		"auto and none":        {strict, `{` + base + `,"tool_choice":{"type":"auto"}}`, ""},
		"prefill":              {strict, `{"model":"m","max_tokens":64,"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"{"}]}`, "prefill"},
		"several":              {strict, `{"model":"m","max_tokens":64,"temperature":1,"tool_choice":{"type":"any"},"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"{"}]}`, "sampling,forced_tool_choice,prefill"},
		"old model takes all":  {old, `{"model":"m","max_tokens":64,"temperature":1,"thinking":{"type":"enabled","budget_tokens":2048},"tool_choice":{"type":"any"},"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"{"}]}`, ""},
		"adaptive on old":      {old, `{` + base + `,"thinking":{"type":"adaptive"}}`, "thinking_adaptive"},
		"permissive takes all": {Permissive, `{` + base + `,"temperature":1,"thinking":{"type":"enabled","budget_tokens":2048},"tool_choice":{"type":"any"}}`, ""},
	} {
		issues, err := Check(tc.caps, []byte(tc.req))
		if err != nil || codes(issues) != tc.want {
			t.Errorf("%s: %q (%v), want %q", name, codes(issues), err, tc.want)
		}
		for _, i := range issues {
			if i.Reason == "" {
				t.Errorf("%s: issue %s has no reason", name, i.Code)
			}
		}
	}
	if _, err := Check(strict, []byte(`[`)); err == nil {
		t.Error("a request that is not JSON was checked")
	}
}

// AC11.3.4: what can be rewritten is, each change is named, and a prefill
// is left as an issue.
func TestAdapt(t *testing.T) {
	strict := Caps{ThinkingAdaptive: true}
	req := `{"model":"m","max_tokens":64,"temperature":0.2,"top_p":0.9,
		"thinking":{"type":"enabled","budget_tokens":4096,"display":"summarized"},
		"tool_choice":{"type":"tool","name":"get_order","disable_parallel_tool_use":true},
		"tools":[{"name":"get_order","input_schema":{"type":"object"}}],
		"messages":[{"role":"user","content":"hi"}]}`
	out, changes, left, err := Adapt(strict, []byte(req))
	if err != nil || len(left) != 0 {
		t.Fatalf("left %v, err %v", left, err)
	}
	var got, want any
	_ = json.Unmarshal(out, &got)
	_ = json.Unmarshal([]byte(`{"model":"m","max_tokens":64,
		"thinking":{"type":"adaptive","display":"summarized"},
		"tool_choice":{"type":"auto","disable_parallel_tool_use":true},
		"tools":[{"name":"get_order","input_schema":{"type":"object"}}],
		"messages":[{"role":"user","content":"hi"}]}`), &want)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("adapted request:\n%s", out)
	}
	joined := strings.Join(changes, "; ")
	for _, part := range []string{"temperature", "top_p", "4096", "adaptive", "get_order", "auto"} {
		if !strings.Contains(joined, part) {
			t.Errorf("changes %q do not mention %s", joined, part)
		}
	}
	if len(changes) != 3 {
		t.Errorf("%d changes, want 3 (sampling, thinking, tool choice): %q", len(changes), changes)
	}
	if again, _ := Check(strict, out); len(again) != 0 {
		t.Errorf("the adapted request still has issues: %v", again)
	}

	// Disabled thinking that the model does not allow: the parameter goes.
	out, changes, left, _ = Adapt(strict, []byte(`{`+base+`,"thinking":{"type":"disabled"}}`))
	if strings.Contains(string(out), "thinking") || len(changes) != 1 || len(left) != 0 {
		t.Errorf("disabled: %s %q %v", out, changes, left)
	}
	// A prefill cannot be rewritten: the request is returned with the issue.
	prefill := `{"model":"m","max_tokens":64,"temperature":1,"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"{"}]}`
	_, changes, left, _ = Adapt(strict, []byte(prefill))
	if codes(left) != "prefill" || len(changes) != 1 {
		t.Errorf("prefill: left %q, changes %q", codes(left), changes)
	}
	// Nothing to do: the bytes come back as they were.
	plain := `{` + base + `}`
	if out, changes, left, _ := Adapt(strict, []byte(plain)); string(out) != plain || len(changes)+len(left) != 0 {
		t.Errorf("plain: %s %q %v", out, changes, left)
	}
}
