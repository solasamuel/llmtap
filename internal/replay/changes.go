package replay

import (
	"encoding/json"
	"reflect"
	"sort"

	"github.com/solasamuel/llmtap/internal/jsonx"
	"github.com/solasamuel/llmtap/internal/model"
)

// Unset stands for a parameter that the request does not carry.
const Unset = "(unset)"

// maxValue is how much of a parameter's value a change shows.
const maxValue = 60

// ParamChange is one way the replayed requests differ from the captured
// ones, and how many cases it applies to.
type ParamChange struct {
	Name     string
	From, To string // JSON text, or Unset
	Cases    int
}

// ParamChanges lists how replaying the cases under the override changes
// their model and parameters, the same change in several cases counted
// once. A parameter the override sets to the value a case already has is
// not a change. A case captured as a stream is replayed without
// streaming, and that is listed too: it is a difference, if a harmless one.
//
// The system prompt is not a parameter and is not listed here.
func ParamChanges(cases []model.Case, o model.Override) []ParamChange {
	return ParamChangesFunc(cases, func(model.Case) model.Override { return o })
}

// ParamChangesFunc is ParamChanges where the override may differ from
// case to case.
func ParamChangesFunc(cases []model.Case, override func(model.Case) model.Override) []ParamChange {
	type key struct{ name, from, to string }
	count := map[key]int{}
	for _, c := range cases {
		o := override(c)
		if c.Stream {
			count[key{"stream", "true", "false"}]++
		}
		if o.Model != nil && *o.Model != c.Model {
			count[key{"model", c.Model, *o.Model}]++
		}
		for name, value := range o.Params {
			had, was := c.Params[name]
			switch {
			case value == nil && !was:
				continue
			case value == nil:
				count[key{name, show(had), Unset}]++
				continue
			}
			to, err := jsonx.Marshal(value)
			if err != nil {
				continue
			}
			if !was {
				count[key{name, Unset, show(to)}]++
			} else if !sameJSON(had, to) {
				count[key{name, show(had), show(to)}]++
			}
		}
	}
	out := make([]ParamChange, 0, len(count))
	for k, n := range count {
		out = append(out, ParamChange{Name: k.name, From: k.from, To: k.to, Cases: n})
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		switch {
		case a.Name != b.Name:
			return a.Name < b.Name
		case a.Cases != b.Cases:
			return a.Cases > b.Cases
		case a.From != b.From:
			return a.From < b.From
		}
		return a.To < b.To
	})
	return out
}

// sameJSON reports whether two JSON texts say the same thing: 0.7 and
// 0.70 do, and so do objects with their keys in another order.
func sameJSON(a, b []byte) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return string(a) == string(b)
	}
	return reflect.DeepEqual(x, y)
}

func show(raw []byte) string {
	if r := []rune(string(raw)); len(r) > maxValue {
		return string(r[:maxValue]) + "…"
	}
	return string(raw)
}
