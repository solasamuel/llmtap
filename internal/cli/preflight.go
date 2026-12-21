package cli

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/solasamuel/llmtap/internal/capability"
	"github.com/solasamuel/llmtap/internal/config"
	"github.com/solasamuel/llmtap/internal/exit"
	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/replay"
	"github.com/solasamuel/llmtap/internal/store"
)

// capabilities is the model table: the embedded one with the
// configuration's rows over it.
func (a *app) capabilities() capability.Table {
	over := make(map[string]capability.Override, len(a.cfg.Models))
	for name, m := range a.cfg.Models {
		over[name] = capability.Override(m)
	}
	return capability.Default().With(over)
}

var _ = capability.Override(config.Model{}) // the two must stay field for field the same

// accepts is the lookup the executor uses: an unlisted model accepts
// everything.
func (a *app) accepts() func(string) capability.Caps {
	table := a.capabilities()
	return func(name string) capability.Caps {
		caps, _ := table.Lookup(name)
		return caps
	}
}

// preflight decides, before a run is created, which of the selected cases
// the run covers: the ones whose request the model they are replayed on
// would accept, as sent or (with adapt) as rewritten. The rest are
// recorded with their reasons and never sent. It warns once for each
// thing the user asked for that could not be done as asked.
func (a *app) preflight(cases []model.Case, o model.Override, compat store.Compat) ([]model.Case, store.Compat, error) {
	table := a.capabilities()
	accepts := a.accepts()
	var kept []model.Case
	unpinned, unknown, thinking := map[string]int{}, map[string]bool{}, 0
	sentAs := map[string]int{}
	for _, c := range cases {
		if replay.NeedsModelMap(c) {
			captured := c.Canonical.Platform
			switch to, mapped := compat.ModelMap[c.Model]; {
			case o.Model != nil:
				sentAs[captured+" → "+*o.Model]++
			case mapped:
				if m, err := replay.MapModel(c, to); err == nil {
					c = m
				}
				sentAs[captured+" → "+to]++
			default:
				compat.Skipped = append(compat.Skipped, store.Skipped{CaseID: c.ID, Model: "the Claude API", Issues: []store.Issue{{Code: "platform_model",
					Reason: fmt.Sprintf("was captured on %s as %s and has no model mapping (pass --model-map '%s=CLAUDE_MODEL', or --model)", captured, c.Model, c.Model)}}})
				continue
			}
		}
		name := replay.ReplayModel(c, o)
		p, err := replay.Prepare(adapters(), accepts, c, o, compat)
		if err != nil {
			// The executor meets the same error and records it against the
			// case, which is where a build failure is reported.
			kept = append(kept, c)
			continue
		}
		if len(p.Issues) > 0 {
			issues := make([]store.Issue, len(p.Issues))
			for i, issue := range p.Issues {
				issues[i] = store.Issue(issue)
			}
			compat.Skipped = append(compat.Skipped, store.Skipped{CaseID: c.ID, Model: name, Issues: issues})
			continue
		}
		kept = append(kept, c)
		if p.Unpinned {
			unpinned[name]++
		}
		if _, known := table.Lookup(name); !known && c.Provider == "anthropic" && o.Model != nil {
			unknown[name] = true
		}
		if historyHasThinking(c.Request) {
			thinking++
		}
	}
	if len(kept) == 0 {
		return nil, compat, exit.Usagef("%s", nothingToSend(len(cases), compat))
	}
	for _, name := range sortedNames(unpinned) {
		note := fmt.Sprintf("sampling was not pinned for %s on %s: the model rejects temperature, so --temperature-zero was not applied and its answers vary from run to run", plural(unpinned[name], "case"), name)
		compat.Notes = append(compat.Notes, note)
	}
	if len(unpinned) > 0 {
		a.log.Warn("temperature 0 was not sent: the model rejects sampling parameters", "models", strings.Join(sortedNames(unpinned), ", "))
	}
	for _, name := range sortedNames(unknown) {
		a.log.Warn("the model is not in llmtap's model table, so its requests were not checked", "model", name, "table_checked", capability.AsOf)
		compat.Notes = append(compat.Notes, fmt.Sprintf("%s is not in llmtap's model table (checked %s): requests were sent to it unchecked. Describe it under models: in llmtap.yaml", name, capability.AsOf))
	}
	for _, key := range sortedNames(sentAs) {
		from, to, _ := strings.Cut(key, " → ")
		compat.Notes = append(compat.Notes, fmt.Sprintf("%s captured on %s: replayed against the Claude API as %s, not on %s", verbPlural(sentAs[key], "case was", "cases were"), from, to, from))
	}
	if thinking > 0 {
		compat.Notes = append(compat.Notes, fmt.Sprintf("%s thinking blocks in the conversation history: they were sent as stored. A model that cannot read a block ignores it", verbPlural(thinking, "case has", "cases have")))
	}
	return kept, compat, nil
}

func verbPlural(n int, one, many string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, one)
	}
	return fmt.Sprintf("%d %s", n, many)
}

func sortedNames[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for name := range m {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// nothingToSend says why no selected case can be replayed. It suggests
// --adapt only when some request has an equivalent --adapt would write.
func nothingToSend(selected int, compat store.Compat) string {
	adaptable, reasons := false, []string{}
	for _, s := range compat.Skipped {
		for _, issue := range s.Issues {
			switch issue.Code {
			case capability.Sampling, capability.ThinkingBudget, capability.ThinkingDisabled, capability.ForcedToolChoice:
				adaptable = true
			}
			if !slices.Contains(reasons, issue.Reason) {
				reasons = append(reasons, issue.Reason)
			}
		}
	}
	var msg string
	if selected == 1 {
		msg = "the selected case cannot be sent: it " + strings.Join(reasons, "; it ")
	} else {
		msg = fmt.Sprintf("none of the %d selected cases can be sent: %s", selected, skippedSummary(compat.Skipped))
	}
	switch {
	case adaptable && !compat.Adapt:
		msg += ". --adapt rewrites the requests that have an equivalent the model accepts"
	case adaptable:
		msg += ". They cannot be rewritten for it"
	}
	return msg
}

// skippedSummary counts skipped cases by reason: "3 use a forced tool
// choice..., 1 ends with ...".
func skippedSummary(skipped []store.Skipped) string {
	counts := map[string]int{}
	for _, s := range skipped {
		for _, issue := range s.Issues {
			counts[issue.Reason]++
		}
	}
	parts := make([]string, 0, len(counts))
	for _, reason := range sortedNames(counts) {
		parts = append(parts, fmt.Sprintf("%s: the request %s", plural(counts[reason], "case"), reason))
	}
	return strings.Join(parts, "; ")
}

// historyHasThinking reports whether an assistant turn of a Messages API
// request carries a thinking block.
func historyHasThinking(req json.RawMessage) bool {
	var doc struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal(req, &doc) != nil {
		return false
	}
	for _, m := range doc.Messages {
		var blocks []struct {
			Type string `json:"type"`
		}
		if m.Role != "assistant" || json.Unmarshal(m.Content, &blocks) != nil {
			continue
		}
		for _, b := range blocks {
			if b.Type == "thinking" || b.Type == "redacted_thinking" {
				return true
			}
		}
	}
	return false
}
