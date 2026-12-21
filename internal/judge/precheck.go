package judge

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"

	"github.com/solasamuel/llmtap/internal/model"
)

// Compare decides whether the new output of a request serves it as well
// as the original. Two things are settled without a model, because they
// need none and a model call costs money and can be wrong: outputs that
// are the same, and an answer that was JSON and no longer is. Everything
// else goes to the judge, with any difference in tool calls spelled out.
//
// The error is non-nil only when the context ends first.
func (j *Judge) Compare(ctx context.Context, in Input) (Result, error) {
	if sameText(RenderOutput(in.Original), RenderOutput(in.New)) {
		return Result{Status: StatusOK, Source: SourceIdentical, CostKnown: true,
			Verdict: Verdict{Outcome: Equivalent, Score: 1, Reason: "identical"}}, nil
	}
	switch was, is := in.Original.StopReason == model.StopRefusal, in.New.StopReason == model.StopRefusal; {
	case was && is:
		return Result{Status: StatusOK, Source: SourceStructural, CostKnown: true,
			Verdict: Verdict{Outcome: Equivalent, Score: 1, Reason: "both are refusals: ORIGINAL was declined and so is NEW"}}, nil
	case is:
		reason := "refusal: ORIGINAL answered and NEW was declined by the provider's safeguards"
		if in.New.StopCategory != "" {
			reason += " (category " + in.New.StopCategory + ")"
		}
		return Result{Status: StatusOK, Source: SourceStructural, CostKnown: true,
			Verdict: Verdict{Outcome: Regressed, Score: 0, Reason: reason}}, nil
	}
	if note := StopChange(in.Original, in.New); note != "" {
		in.Notes = append(append([]string(nil), in.Notes...), note)
	}
	if formatBreak(in.Original, in.New) {
		return Result{Status: StatusOK, Source: SourceStructural, CostKnown: true,
			Verdict: Verdict{Outcome: Regressed, Score: 0, Reason: "format break: ORIGINAL is valid JSON and NEW is not"}}, nil
	}
	if note := toolCallDiff(in.Original, in.New); note != "" {
		in.Notes = append(append([]string(nil), in.Notes...), note)
	}
	return j.decide(ctx, Render(in, j.Limits))
}

// StopChange describes a new answer that stopped for another reason than
// the original did, or returns "" if it did not. An original with no
// stop reason says nothing.
func StopChange(original, replayed model.Output) string {
	was, is := stopName(original), stopName(replayed)
	if was == "" || is == "" || was == is {
		return ""
	}
	note := fmt.Sprintf("the stop reasons differ: ORIGINAL stopped with %s; NEW stopped with %s", was, is)
	switch replayed.StopReason {
	case model.StopMaxTokens:
		note += " (NEW was cut short at the token limit, so it may be incomplete)"
	case model.StopPauseTurn:
		note += " (NEW is a paused turn: the provider stopped before the answer was finished)"
	case model.StopRefusal:
		note += " (NEW was declined by the provider's safeguards)"
	}
	if original.StopReason == model.StopRefusal {
		note += " (ORIGINAL was declined by the provider's safeguards)"
	}
	return note
}

// stopName is the provider's own word for why an output stopped, or
// failing that the canonical one.
func stopName(o model.Output) string {
	if o.ProviderStopReason != "" {
		return o.ProviderStopReason
	}
	return o.StopReason
}

// StopName is the name reports use for why an output stopped.
func StopName(o model.Output) string { return stopName(o) }

// sameText compares two texts with every run of whitespace taken as one
// space. Nothing else is forgiven: a change of case or punctuation is a
// change.
func sameText(a, b string) bool {
	return strings.Join(strings.Fields(a), " ") == strings.Join(strings.Fields(b), " ")
}

// formatBreak reports an original answer that is a JSON object or array
// where the new one is not JSON of that kind. A bare number, string or
// word is valid JSON too, but it is also just an answer, so it proves
// nothing about a format.
func formatBreak(original, replayed model.Output) bool {
	if hasToolCall(original) || hasToolCall(replayed) {
		return false
	}
	return isStructuredJSON(original.Text()) && !isStructuredJSON(replayed.Text())
}

func hasToolCall(o model.Output) bool {
	for _, b := range o.Blocks {
		if b.Type == model.BlockToolUse {
			return true
		}
	}
	return false
}

func isStructuredJSON(s string) bool {
	s = strings.TrimSpace(s)
	// A code fence around the whole answer is wrapping, not content.
	if strings.HasPrefix(s, "```") && strings.HasSuffix(s, "```") && len(s) >= 6 {
		s = strings.TrimSuffix(s[3:], "```")
		if i := strings.IndexByte(s, '\n'); i >= 0 {
			s = s[i+1:] // drop the language tag
		}
		s = strings.TrimSpace(s)
	}
	if s == "" || (s[0] != '{' && s[0] != '[') {
		return false
	}
	return json.Valid([]byte(s))
}

// toolCallDiff describes how the tool calls of two outputs differ, or
// returns "" if they are the same calls with the same arguments.
func toolCallDiff(original, replayed model.Output) string {
	a, b := toolCalls(original), toolCalls(replayed)
	if len(a) == 0 && len(b) == 0 {
		return ""
	}
	names := func(calls []model.Block) string {
		if len(calls) == 0 {
			return "no tool"
		}
		out := make([]string, len(calls))
		for i, c := range calls {
			out[i] = c.Name
		}
		return strings.Join(out, ", ")
	}
	if names(a) != names(b) {
		return fmt.Sprintf("the tool calls differ: ORIGINAL calls %s; NEW calls %s", names(a), names(b))
	}
	var diffs []string
	for i := range a {
		if !sameJSON(a[i].Input, b[i].Input) {
			diffs = append(diffs, fmt.Sprintf("the arguments of the call to %s differ: ORIGINAL %s; NEW %s", a[i].Name, arguments(a[i]), arguments(b[i])))
		}
	}
	return strings.Join(diffs, "; ")
}

func toolCalls(o model.Output) []model.Block {
	var calls []model.Block
	for _, b := range o.Blocks {
		if b.Type == model.BlockToolUse {
			calls = append(calls, b)
		}
	}
	return calls
}

// maxArguments is how much of a tool call's arguments a note quotes.
const maxArguments = 400

func arguments(b model.Block) string {
	s := strings.TrimSpace(string(b.Input))
	if s == "" {
		return "{}"
	}
	if len(s) > maxArguments {
		return strings.ToValidUTF8(s[:maxArguments], "") + "…"
	}
	return s
}

// sameJSON reports whether two JSON texts say the same thing, whatever
// their spacing or key order.
func sameJSON(a, b json.RawMessage) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return strings.TrimSpace(string(a)) == strings.TrimSpace(string(b))
	}
	return reflect.DeepEqual(x, y)
}
