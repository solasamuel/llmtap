// Package capability knows which request features each Claude model
// accepts, so that a replay on another model can say, before anything is
// sent, which cases that model would reject, and rewrite the ones that
// have an equivalent.
package capability

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/solasamuel/llmtap/internal/jsonx"
)

// AsOf is the day the embedded table was checked against the API
// documentation. Models change; the configuration overrides the table.
const AsOf = "2026-11-03"

// Caps says what a model accepts.
type Caps struct {
	Sampling         bool // temperature, top_p and top_k
	ThinkingBudget   bool // thinking: {type: "enabled", budget_tokens: N}
	ThinkingAdaptive bool // thinking: {type: "adaptive"}
	ThinkingDisabled bool // thinking: {type: "disabled"}
	ForcedToolChoice bool // tool_choice of type "any" or "tool"
	Prefill          bool // a conversation that ends with an assistant turn
}

// Permissive accepts everything. It is what a model that is not in the
// table is taken to be: llmtap does not refuse to send what it merely
// does not know about.
var Permissive = Caps{Sampling: true, ThinkingBudget: true, ThinkingAdaptive: true, ThinkingDisabled: true, ForcedToolChoice: true, Prefill: true}

// Override changes some fields of a model's row and leaves the rest.
type Override struct {
	Sampling, ThinkingBudget, ThinkingAdaptive, ThinkingDisabled, ForcedToolChoice, Prefill *bool
}

// Rows are written as what the model accepts beyond adaptive thinking.
// Where a model accepts a setting only at some effort levels (disabled
// thinking on Claude Opus 5 and Claude Haiku 5.5), the row says it
// accepts it: the request may be one of the accepted ones.
var embedded = map[string]Caps{
	"claude-fable-5-2":  {ThinkingAdaptive: true},
	"claude-mythos-5-2": {ThinkingAdaptive: true},
	"claude-fable-5-1":  {ThinkingAdaptive: true},
	"claude-mythos-5-1": {ThinkingAdaptive: true},
	"claude-fable-5":    {ThinkingAdaptive: true, ForcedToolChoice: true},
	"claude-opus-5-5":   {ThinkingAdaptive: true},
	"claude-opus-5":     {ThinkingAdaptive: true, ThinkingDisabled: true, ForcedToolChoice: true},
	"claude-opus-4-8":   {ThinkingAdaptive: true, ThinkingDisabled: true, ForcedToolChoice: true},
	"claude-opus-4-7":   {ThinkingAdaptive: true, ThinkingDisabled: true, ForcedToolChoice: true},
	"claude-opus-4-6":   {Sampling: true, ThinkingBudget: true, ThinkingAdaptive: true, ThinkingDisabled: true, ForcedToolChoice: true},
	"claude-sonnet-5-5": {ThinkingAdaptive: true},
	"claude-sonnet-5":   {ThinkingAdaptive: true, ThinkingDisabled: true, ForcedToolChoice: true},
	"claude-sonnet-4-6": {Sampling: true, ThinkingBudget: true, ThinkingAdaptive: true, ThinkingDisabled: true, ForcedToolChoice: true},
	"claude-haiku-5-5":  {ThinkingAdaptive: true, ThinkingDisabled: true, ForcedToolChoice: true},
	"claude-haiku-4-5":  {Sampling: true, ThinkingBudget: true, ThinkingDisabled: true, ForcedToolChoice: true, Prefill: true},
}

// Table maps model ids to what they accept.
type Table struct{ rows map[string]Caps }

// Default is the embedded table.
func Default() Table { return Table{rows: embedded} }

// With returns a table with the overrides applied: each changes the
// fields it names in the model's row, or in a permissive row if the
// model has none.
func (t Table) With(over map[string]Override) Table {
	out := make(map[string]Caps, len(t.rows)+len(over))
	for name, c := range t.rows {
		out[name] = c
	}
	for name, o := range over {
		c, ok := out[name]
		if !ok {
			c = Permissive
		}
		for _, f := range []struct {
			set *bool
			to  *bool
		}{{o.Sampling, &c.Sampling}, {o.ThinkingBudget, &c.ThinkingBudget}, {o.ThinkingAdaptive, &c.ThinkingAdaptive},
			{o.ThinkingDisabled, &c.ThinkingDisabled}, {o.ForcedToolChoice, &c.ForcedToolChoice}, {o.Prefill, &c.Prefill}} {
			if f.set != nil {
				*f.to = *f.set
			}
		}
		out[name] = c
	}
	return Table{rows: out}
}

// Models lists the models in the table, sorted.
func (t Table) Models() []string {
	out := make([]string, 0, len(t.rows))
	for name := range t.rows {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// Lookup finds a model's row. The id must match exactly, except that a
// release date on the end ("-20251001") is ignored. A model that is not
// listed is reported as unknown, with the permissive row.
func (t Table) Lookup(name string) (Caps, bool) {
	if c, ok := t.rows[name]; ok {
		return c, true
	}
	if base, ok := undated(name); ok {
		if c, ok := t.rows[base]; ok {
			return c, true
		}
	}
	return Permissive, false
}

// undated strips a trailing "-YYYYMMDD".
func undated(name string) (string, bool) {
	const suffix = len("-20060102")
	if len(name) <= suffix || name[len(name)-suffix] != '-' {
		return "", false
	}
	for _, c := range name[len(name)-suffix+1:] {
		if c < '0' || c > '9' {
			return "", false
		}
	}
	return name[:len(name)-suffix], true
}

// Issue codes.
const (
	Sampling         = "sampling"
	ThinkingBudget   = "thinking_budget"
	ThinkingAdaptive = "thinking_adaptive"
	ThinkingDisabled = "thinking_disabled"
	ForcedToolChoice = "forced_tool_choice"
	Prefill          = "prefill"
)

// Issue is one thing in a request that the model does not accept.
type Issue struct {
	Code   string `json:"code"`
	Reason string `json:"reason"` // for people; the same for every case with the same cause
}

var samplingParams = []string{"temperature", "top_p", "top_k"}

// Check lists what a Messages API request asks for that the model does
// not accept, in a fixed order.
func Check(c Caps, req []byte) ([]Issue, error) {
	top, err := jsonx.Object(req)
	if err != nil {
		return nil, fmt.Errorf("request: %w", err)
	}
	return check(c, top), nil
}

func check(c Caps, top map[string]json.RawMessage) []Issue {
	var out []Issue
	if !c.Sampling {
		if set := present(top, samplingParams); len(set) > 0 {
			out = append(out, Issue{Sampling, "sets " + strings.Join(set, ", ") + ", which the model rejects"})
		}
	}
	switch field(top["thinking"], "type") {
	case "enabled":
		if !c.ThinkingBudget {
			out = append(out, Issue{ThinkingBudget, "asks for a fixed thinking budget, which the model rejects"})
		}
	case "adaptive":
		if !c.ThinkingAdaptive {
			out = append(out, Issue{ThinkingAdaptive, "asks for adaptive thinking, which the model does not have"})
		}
	case "disabled":
		if !c.ThinkingDisabled {
			out = append(out, Issue{ThinkingDisabled, "turns thinking off, which the model does not allow"})
		}
	}
	if kind := field(top["tool_choice"], "type"); !c.ForcedToolChoice && (kind == "any" || kind == "tool") {
		out = append(out, Issue{ForcedToolChoice, "uses a forced tool choice, which the model rejects"})
	}
	if !c.Prefill && endsWithAssistant(top["messages"]) {
		out = append(out, Issue{Prefill, "ends with an assistant turn (a prefill), which the model does not accept"})
	}
	return out
}

// Adapt rewrites what has an equivalent the model accepts: sampling
// parameters are removed, a fixed thinking budget becomes adaptive
// thinking, thinking that may not be turned off is left to the model's
// default, and a forced tool choice becomes "auto". It returns the
// request, one line per change, and the issues that are left: a prefill
// has no equivalent, and nor does adaptive thinking on a model without it.
// A request with nothing to change is returned as it was given.
func Adapt(c Caps, req []byte) ([]byte, []string, []Issue, error) {
	top, err := jsonx.Object(req)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("request: %w", err)
	}
	var changes []string
	var left []Issue
	for _, issue := range check(c, top) {
		switch issue.Code {
		case Sampling:
			set := present(top, samplingParams)
			for _, name := range set {
				delete(top, name)
			}
			changes = append(changes, "removed "+strings.Join(set, ", "))
		case ThinkingBudget:
			if !c.ThinkingAdaptive {
				left = append(left, issue)
				continue
			}
			thinking, err := jsonx.Object(top["thinking"])
			if err != nil {
				return nil, nil, nil, fmt.Errorf("request: thinking: %w", err)
			}
			budget := strings.TrimSpace(string(thinking["budget_tokens"]))
			delete(thinking, "budget_tokens")
			thinking["type"] = json.RawMessage(`"adaptive"`)
			if top["thinking"], err = jsonx.Marshal(thinking); err != nil {
				return nil, nil, nil, err
			}
			change := "thinking: fixed budget → adaptive"
			if budget != "" {
				change = "thinking: fixed budget of " + budget + " tokens → adaptive"
			}
			changes = append(changes, change)
		case ThinkingDisabled:
			delete(top, "thinking")
			changes = append(changes, "thinking: disabled → the model's default (it cannot be turned off)")
		case ForcedToolChoice:
			choice, err := jsonx.Object(top["tool_choice"])
			if err != nil {
				return nil, nil, nil, fmt.Errorf("request: tool_choice: %w", err)
			}
			was := "any tool"
			if name, _ := jsonx.String(choice["name"]); name != "" {
				was = "tool " + name
			}
			delete(choice, "name")
			choice["type"] = json.RawMessage(`"auto"`)
			if top["tool_choice"], err = jsonx.Marshal(choice); err != nil {
				return nil, nil, nil, err
			}
			changes = append(changes, "tool_choice: forced ("+was+") → auto")
		default:
			left = append(left, issue)
		}
	}
	if len(changes) == 0 {
		return req, nil, left, nil
	}
	out, err := jsonx.Marshal(top)
	return out, changes, left, err
}

func present(top map[string]json.RawMessage, names []string) []string {
	var out []string
	for _, name := range names {
		if !jsonx.Absent(top[name]) {
			out = append(out, name)
		}
	}
	return out
}

// field reads a string field of an object, or "".
func field(raw json.RawMessage, name string) string {
	if jsonx.Kind(raw) != '{' {
		return ""
	}
	m, err := jsonx.Object(raw)
	if err != nil {
		return ""
	}
	s, _ := jsonx.String(m[name])
	return s
}

func endsWithAssistant(raw json.RawMessage) bool {
	if jsonx.Kind(raw) != '[' {
		return false
	}
	msgs, err := jsonx.Array(raw)
	if err != nil || len(msgs) == 0 {
		return false
	}
	return field(msgs[len(msgs)-1], "role") == "assistant"
}
