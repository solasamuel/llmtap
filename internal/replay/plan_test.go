package replay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/solasamuel/llmtap/internal/adapter"
	"github.com/solasamuel/llmtap/internal/adapter/anthropic"
	"github.com/solasamuel/llmtap/internal/adapter/openai"
	"github.com/solasamuel/llmtap/internal/jsonx"
	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/redact"
	"github.com/solasamuel/llmtap/internal/store"
)

var (
	ctx      = context.Background()
	registry = adapter.Registry{anthropic.Adapter{}, openai.Adapter{}}
)

func ptr[T any](v T) *T { return &v }

// TC-082: parameter flags carry JSON-typed values (AC6.1.1).
func TestParseParam(t *testing.T) {
	for _, tt := range []struct {
		in   string
		name string
		want any
	}{
		{"temperature=0", "temperature", json.Number("0")},
		{"temperature=0.10", "temperature", json.Number("0.10")},
		{`stop=["x","y"]`, "stop", []any{"x", "y"}},
		{"top_k=null", "top_k", nil},
		{"logprobs=true", "logprobs", true},
		{`metadata={"team":"a=b"}`, "metadata", map[string]any{"team": "a=b"}},
		{`user="42"`, "user", "42"},
		// What is not JSON is taken as the text it is.
		{"service_tier=auto", "service_tier", "auto"},
		{"stop=END OF ANSWER", "stop", "END OF ANSWER"},
		{" seed = 7 ", "seed", json.Number("7")},
	} {
		name, got, err := ParseParam(tt.in)
		if err != nil || name != tt.name || !reflect.DeepEqual(got, tt.want) {
			t.Errorf("ParseParam(%q) = %q, %#v, %v; want %q, %#v", tt.in, name, got, err, tt.name, tt.want)
		}
	}
	for _, bad := range []string{"", "temperature", "=0", "temperature=", " =1"} {
		if _, _, err := ParseParam(bad); err == nil {
			t.Errorf("ParseParam(%q) was accepted", bad)
		}
	}
}

func TestParsePatch(t *testing.T) {
	for in, want := range map[string]model.Patch{
		"careful=>careless":       {Find: "careful", Replace: "careless"},
		"Answer briefly.=>":       {Find: "Answer briefly.", Replace: ""},
		"a => b":                  {Find: "a ", Replace: " b"}, // spaces are part of the text
		"x=>y=>z":                 {Find: "x", Replace: "y=>z"},
		"first line\nsecond=>one": {Find: "first line\nsecond", Replace: "one"},
	} {
		if got, err := ParsePatch(in); err != nil || got != want {
			t.Errorf("ParsePatch(%q) = %+v, %v; want %+v", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "careful", "=>careless", "old=new"} {
		if _, err := ParsePatch(bad); err == nil {
			t.Errorf("ParsePatch(%q) was accepted", bad)
		}
	}
}

// TC-082: the flags combine into one Override (AC6.1.1).
func TestBuildOverride(t *testing.T) {
	o, err := BuildOverride(Flags{
		Prompt: ptr("You are terse."),
		Model:  "claude-next",
		Params: []string{"temperature=0", `stop=["x"]`, "top_k=null"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if *o.Prompt != "You are terse." || *o.Model != "claude-next" || len(o.PromptPatch) != 0 {
		t.Errorf("override: %+v", o)
	}
	want := map[string]any{"temperature": json.Number("0"), "stop": []any{"x"}, "top_k": nil}
	if !reflect.DeepEqual(o.Params, want) {
		t.Errorf("params = %#v, want %#v", o.Params, want)
	}
	if v, ok := o.Params["top_k"]; !ok || v != nil {
		t.Error("null must stay in the override as a delete, not vanish")
	}

	o, err = BuildOverride(Flags{Patches: []string{"careful=>careless", "one=>two"}})
	if err != nil || len(o.PromptPatch) != 2 || o.PromptPatch[1] != (model.Patch{Find: "one", Replace: "two"}) || o.Prompt != nil || o.Model != nil {
		t.Errorf("patches: %+v, %v", o, err)
	}
	if o, err := BuildOverride(Flags{}); err != nil || !o.IsZero() {
		t.Errorf("no flags: %+v, %v", o, err)
	}
	// An empty prompt file is a deliberate "no system prompt".
	if o, err := BuildOverride(Flags{Prompt: ptr("")}); err != nil || o.Prompt == nil || *o.Prompt != "" {
		t.Errorf("empty prompt: %+v, %v", o, err)
	}

	for name, f := range map[string]Flags{
		"prompt with patch":  {Prompt: ptr("x"), Patches: []string{"a=>b"}},
		"bad patch":          {Patches: []string{"nothing to find"}},
		"bad param":          {Params: []string{"temperature"}},
		"param given twice":  {Params: []string{"temperature=0", "temperature=1"}},
		"reserved: model":    {Params: []string{"model=x"}},
		"reserved: stream":   {Params: []string{"stream=true"}},
		"reserved: messages": {Params: []string{"messages=[]"}},
		"blank model":        {Model: "  "},
	} {
		if _, err := BuildOverride(f); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

// AC6.3.2 / TC-093: --temperature-zero sets temperature 0 unless the user
// set temperature themselves.
func TestTemperatureZeroPrecedence(t *testing.T) {
	o, err := BuildOverride(Flags{TemperatureZero: true})
	if err != nil || !reflect.DeepEqual(o.Params, map[string]any{"temperature": json.Number("0")}) {
		t.Errorf("alone: %#v, %v", o.Params, err)
	}
	o, err = BuildOverride(Flags{TemperatureZero: true, Params: []string{"temperature=0.7", "top_p=0.9"}})
	if err != nil || o.Params["temperature"] != json.Number("0.7") || len(o.Params) != 2 {
		t.Errorf("with an explicit temperature: %#v, %v", o.Params, err)
	}
	// Deleting temperature is also the user's explicit choice.
	o, err = BuildOverride(Flags{TemperatureZero: true, Params: []string{"temperature=null"}})
	if v, ok := o.Params["temperature"]; err != nil || !ok || v != nil {
		t.Errorf("with temperature deleted: %#v, %v", o.Params, err)
	}
	// It is a change, so it is not a baseline.
	if o, _ := BuildOverride(Flags{TemperatureZero: true}); o.IsZero() {
		t.Error("an override that pins temperature is reported as no change")
	}
}

func testEngine(t testing.TB) *redact.Engine {
	t.Helper()
	e, err := redact.New(redact.Options{Salt: bytes.Repeat([]byte{0x5a}, 32), Normalise: func(provider string, req, resp []byte) (model.Case, error) {
		ad, ok := registry.ByName(provider)
		if !ok {
			return model.Case{}, errors.New("no adapter for " + provider)
		}
		return ad.Normalise(req, resp)
	}})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// spec is one captured exchange.
type spec struct {
	provider, model, system, user, reply string
	stream                               bool
	extra                                map[string]any
	tags                                 []string
}

func (s spec) redacted(t testing.TB, e *redact.Engine) redact.Redacted {
	t.Helper()
	if s.provider == "" {
		s.provider = "anthropic"
	}
	if s.model == "" {
		s.model = "claude-a"
	}
	if s.reply == "" {
		s.reply = "ok"
	}
	req := map[string]any{"model": s.model}
	for k, v := range s.extra {
		req[k] = v
	}
	var resp map[string]any
	endpoint := "/v1/messages"
	if s.provider == "openai" {
		endpoint = "/v1/chat/completions"
		var msgs []any
		if s.system != "" {
			msgs = append(msgs, map[string]any{"role": "system", "content": s.system})
		}
		req["messages"] = append(msgs, map[string]any{"role": "user", "content": s.user})
		resp = map[string]any{"object": "chat.completion", "model": s.model, "usage": map[string]any{"prompt_tokens": 100, "completion_tokens": 20},
			"choices": []any{map[string]any{"index": 0, "finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": s.reply}}}}
	} else {
		req["max_tokens"] = 256
		if s.system != "" {
			req["system"] = s.system
		}
		if s.stream {
			req["stream"] = true
		}
		req["messages"] = []any{map[string]any{"role": "user", "content": s.user}}
		resp = map[string]any{"type": "message", "role": "assistant", "model": s.model, "stop_reason": "end_turn",
			"content": []any{map[string]any{"type": "text", "text": s.reply}}, "usage": map[string]any{"input_tokens": 100, "output_tokens": 20}}
	}
	reqJSON, _ := jsonx.Marshal(req)
	respJSON, _ := jsonx.Marshal(resp)
	ad, _ := registry.ByName(s.provider)
	c, err := ad.Normalise(reqJSON, respJSON)
	if err != nil {
		t.Fatal(err)
	}
	c.Provider, c.Endpoint, c.Stream = s.provider, endpoint, s.stream
	c.CapturedAt = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	c.Headers = map[string][]string{"Anthropic-Version": {"2023-06-01"}}
	r, err := e.Apply(c)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// goldenWith writes a golden store holding the given exchanges, ids 1..n in
// order, and reopens it read-only, as replay does.
func goldenWith(t testing.TB, specs ...spec) *store.Golden {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cases.db")
	g, err := store.OpenGolden(ctx, path, store.ReadWrite)
	if err != nil {
		t.Fatal(err)
	}
	e := testEngine(t)
	for _, s := range specs {
		if _, err := g.SaveCase(ctx, s.redacted(t, e), store.SaveOptions{Tags: s.tags}); err != nil {
			t.Fatal(err)
		}
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	g, err = store.OpenGolden(ctx, path, store.ReadOnly)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close() })
	return g
}

func numbered(n int, edit func(i int, s *spec)) []spec {
	out := make([]spec, n)
	for i := range out {
		out[i] = spec{system: "Be brief.", user: fmt.Sprintf("question %d", i+1)}
		if edit != nil {
			edit(i, &out[i])
		}
	}
	return out
}

func idsOf(cases []model.Case) []int64 {
	out := make([]int64, len(cases))
	for i, c := range cases {
		out[i] = c.ID
	}
	return out
}

// TC-085: sampling picks the same cases for the same seed and different
// ones for another (AC6.1.4).
func TestSamplingIsDeterministic(t *testing.T) {
	g := goldenWith(t, numbered(100, nil)...)
	pick := func(seed uint64) []int64 {
		t.Helper()
		cases, err := Select(ctx, g, Selection{Sample: 10, Seed: seed})
		if err != nil {
			t.Fatal(err)
		}
		return idsOf(cases)
	}
	a, again, b := pick(7), pick(7), pick(8)
	if len(a) != 10 || !slices.Equal(a, again) {
		t.Errorf("seed 7 twice: %v and %v", a, again)
	}
	if slices.Equal(a, b) {
		t.Errorf("seeds 7 and 8 picked the same cases: %v", a)
	}
	if !slices.IsSorted(a) || len(slices.Compact(slices.Clone(a))) != 10 {
		t.Errorf("a sample is ordered by id and has no repeats: %v", a)
	}
	// Pinned: the same seed must pick the same cases in every release, or a
	// run could not be repeated after an upgrade.
	if want := Sample(seq(100), 10, 7); !slices.Equal(a, want) {
		t.Errorf("Select and Sample disagree: %v, %v", a, want)
	}
	if got, want := Sample(seq(20), 5, 1), []int64{2, 7, 8, 14, 20}; !slices.Equal(got, want) {
		t.Errorf("Sample(1..20, 5, seed 1) = %v, want %v", got, want)
	}
	// Not a prefix: a sample reaches across the whole selection.
	if a[9] <= 10 {
		t.Errorf("the sample is the first ten ids: %v", a)
	}
	for _, n := range []int{100, 250} {
		if got := Sample(seq(100), n, 7); len(got) != 100 {
			t.Errorf("a sample of %d from 100 has %d cases", n, len(got))
		}
	}
	if got := Sample(seq(100), 0, 7); len(got) != 100 {
		t.Errorf("no sample size means everything; got %d", len(got))
	}
}

func seq(n int) []int64 {
	out := make([]int64, n)
	for i := range out {
		out[i] = int64(i + 1)
	}
	return out
}

func TestSelection(t *testing.T) {
	g := goldenWith(t, numbered(30, func(i int, s *spec) {
		if i%3 == 0 {
			s.model = "claude-b"
		}
		if i >= 20 {
			s.system = "Be thorough."
		}
		if i%2 == 0 {
			s.tags = []string{"even"}
		}
	})...)
	thorough := model.PromptFingerprint("Be thorough.")
	for _, tt := range []struct {
		name string
		s    Selection
		want []int64
	}{
		{"everything", Selection{}, seq(30)},
		{"prompt id", Selection{Filter: store.Filter{PromptFP: thorough}}, seq(30)[20:]},
		{"filter", Selection{Filter: store.Filter{Model: "claude-b", Tag: "even"}}, []int64{1, 7, 13, 19, 25}},
		{"ids", Selection{Filter: store.Filter{IDs: []int64{30, 2, 99}}}, []int64{2, 30}},
		{"limit", Selection{Filter: store.Filter{Limit: 3}}, []int64{1, 2, 3}},
		{"filter and limit", Selection{Filter: store.Filter{PromptFP: thorough, Limit: 2}}, []int64{21, 22}},
	} {
		cases, err := Select(ctx, g, tt.s)
		if err != nil || !slices.Equal(idsOf(cases), tt.want) {
			t.Errorf("%s: %v, %v; want %v", tt.name, idsOf(cases), err, tt.want)
		}
	}
	// Sampling is from the filtered cases, and a limit then caps the sample.
	sampled, err := Select(ctx, g, Selection{Filter: store.Filter{PromptFP: thorough}, Sample: 4, Seed: 3})
	if err != nil || len(sampled) != 4 || sampled[0].ID < 21 {
		t.Errorf("sample of a filter: %v, %v", idsOf(sampled), err)
	}
	capped, err := Select(ctx, g, Selection{Filter: store.Filter{PromptFP: thorough, Limit: 2}, Sample: 4, Seed: 3})
	if err != nil || !slices.Equal(idsOf(capped), idsOf(sampled)[:2]) {
		t.Errorf("limit after sample: %v, want %v", idsOf(capped), idsOf(sampled)[:2])
	}
	if _, err := Select(ctx, g, Selection{Sample: -1}); err == nil {
		t.Error("a negative sample size was accepted")
	}
}

// TC-083 at the level of the guard: one prompt file is never written over
// different system prompts (AC6.1.2).
func TestPromptTargetGuard(t *testing.T) {
	g := goldenWith(t, numbered(6, func(i int, s *spec) {
		s.system = []string{"Be brief.", "Be brief.", "Be thorough.", "", "Be brief.", "Be thorough."}[i]
	})...)
	all, err := Select(ctx, g, Selection{})
	if err != nil {
		t.Fatal(err)
	}
	replace := model.Override{Prompt: ptr("You are terse.")}

	err = CheckPromptTarget(all, replace)
	var amb *AmbiguousPromptError
	if !errors.As(err, &amb) {
		t.Fatalf("error = %v, want an AmbiguousPromptError", err)
	}
	var got []string
	for _, p := range amb.Prompts {
		got = append(got, fmt.Sprintf("%s %d %q", p.Fingerprint, p.Cases, p.Preview))
	}
	want := []string{
		fmt.Sprintf("%s 3 %q", model.PromptFingerprint("Be brief."), "Be brief."),
		fmt.Sprintf("%s 2 %q", model.PromptFingerprint("Be thorough."), "Be thorough."),
		fmt.Sprintf("%s 1 %q", model.NoPrompt, ""),
	}
	if !slices.Equal(got, want) {
		t.Errorf("prompts:\n got %v\nwant %v", got, want)
	}
	for _, mention := range []string{model.PromptFingerprint("Be brief."), model.PromptFingerprint("Be thorough."), "--prompt-id", "--prompt-patch", "3 different"} {
		if !strings.Contains(err.Error(), mention) {
			t.Errorf("the error does not mention %q:\n%v", mention, err)
		}
	}

	one, _ := Select(ctx, g, Selection{Filter: store.Filter{PromptFP: model.PromptFingerprint("Be brief.")}})
	for name, tc := range map[string]struct {
		cases []model.Case
		o     model.Override
	}{
		"one fingerprint":           {one, replace},
		"a patch edits each prompt": {all, model.Override{PromptPatch: []model.Patch{{Find: "Be", Replace: "Stay"}}}},
		"model only":                {all, model.Override{Model: ptr("claude-next")}},
		"no override":               {all, model.Override{}},
		"no cases":                  {nil, replace},
	} {
		if err := CheckPromptTarget(tc.cases, tc.o); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}
