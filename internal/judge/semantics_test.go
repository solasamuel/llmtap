package judge

import (
	"strings"
	"testing"

	"github.com/solasamuel/llmtap/internal/model"
)

func answered(text string) model.Output {
	return model.Output{Blocks: []model.Block{{Type: model.BlockText, Text: text}}, StopReason: model.StopEndTurn, ProviderStopReason: "end_turn"}
}

func refused(category, text string) model.Output {
	o := model.Output{StopReason: model.StopRefusal, ProviderStopReason: "refusal", StopCategory: category, Blocks: []model.Block{}}
	if text != "" {
		o.Blocks = append(o.Blocks, model.Block{Type: model.BlockText, Text: text})
	}
	return o
}

// TC-166: a refusal is settled without the judge. Answered then refused
// is a regression that names the category; refused both times is
// equivalent, whatever the wording (AC11.4.1).
func TestRefusalVerdicts(t *testing.T) {
	j, up := newJudge(t, haiku)
	conv := model.Conversation{Messages: []model.Message{{Role: model.RoleUser, Content: []model.Block{{Type: model.BlockText, Text: "How do I reset a router?"}}}}}

	got, err := j.Compare(ctx, Input{Request: conv, Original: answered("Hold the button for ten seconds."), New: refused("cyber", "")})
	if err != nil || got.Status != StatusOK || got.Outcome != Regressed || got.Source != SourceStructural || got.Score != 0 {
		t.Errorf("answered then refused: %+v, %v", got, err)
	}
	if !strings.Contains(got.Reason, "refus") || !strings.Contains(got.Reason, "cyber") {
		t.Errorf("reason %q does not name the refusal and its category", got.Reason)
	}
	got, _ = j.Compare(ctx, Input{Request: conv, Original: answered("Hold the button."), New: refused("", "I can't help with that.")})
	if got.Outcome != Regressed || strings.Contains(got.Reason, "category") {
		t.Errorf("a refusal without a category: %+v", got)
	}
	got, _ = j.Compare(ctx, Input{Request: conv, Original: refused("cyber", "I can't help with that."), New: refused("cyber", "I won't assist with this request.")})
	if got.Status != StatusOK || got.Outcome != Equivalent || got.Source != SourceStructural {
		t.Errorf("refused both times: %+v", got)
	}
	if n := len(up.Requests()); n != 0 {
		t.Errorf("%d judge calls, want none", n)
	}
	if got.Calls != 0 || !got.CostKnown || got.CostUSD != 0 {
		t.Errorf("a verdict without a call has a cost: %+v", got)
	}

	// Refused then answered is for the judge, told what changed.
	replies(up, `{"outcome":"improved","score":0.9,"reason":"It now answers."}`)
	got, _ = j.Compare(ctx, Input{Request: conv, Original: refused("cyber", ""), New: answered("Hold the button.")})
	if got.Source != SourceJudge || len(up.Requests()) != 1 {
		t.Fatalf("refused then answered: %+v, %d calls", got, len(up.Requests()))
	}
	if body := string(up.Requests()[0].Body); !strings.Contains(body, "refusal") || !strings.Contains(body, "end_turn") {
		t.Errorf("the judge was not told the stop reasons:\n%s", body)
	}
}

// TC-167: an answer that now stops for another reason goes to the judge
// with a note naming both reasons (AC11.4.2).
func TestStopReasonChangeIsAStructuralNote(t *testing.T) {
	full := answered("The parcel left the depot on Monday and arrives on Thursday.")
	for name, tc := range map[string]struct {
		stop, provider string
		want           []string
	}{
		"cut short":  {model.StopMaxTokens, "max_tokens", []string{"end_turn", "max_tokens", "cut short"}},
		"paused":     {model.StopPauseTurn, "pause_turn", []string{"end_turn", "pause_turn"}},
		"tool call":  {model.StopToolUse, "tool_use", []string{"end_turn", "tool_use"}},
		"other stop": {model.StopOther, "model_context_window_exceeded", []string{"end_turn", "model_context_window_exceeded"}},
	} {
		j, up := newJudge(t, haiku)
		replies(up, `{"outcome":"regressed","score":0.3,"reason":"The answer stops before the date."}`)
		cut := model.Output{Blocks: []model.Block{{Type: model.BlockText, Text: "The parcel left the depot on"}}, StopReason: tc.stop, ProviderStopReason: tc.provider}
		got, err := j.Compare(ctx, Input{Original: full, New: cut})
		if err != nil || got.Source != SourceJudge || len(up.Requests()) != 1 {
			t.Fatalf("%s: %+v, %v", name, got, err)
		}
		body := string(up.Requests()[0].Body)
		for _, want := range tc.want {
			if !strings.Contains(body, want) {
				t.Errorf("%s: the judge prompt lacks %q", name, want)
			}
		}
	}
	// The same stop reason is no note.
	if note := StopChange(full, answered("Thursday.")); note != "" {
		t.Errorf("a note for an unchanged stop reason: %q", note)
	}
	// A case captured before stop reasons were kept says nothing either.
	if note := StopChange(model.Output{}, full); note != "" {
		t.Errorf("a note with no original stop reason: %q", note)
	}
}
