package replay

import (
	"fmt"
	"testing"

	"github.com/solasamuel/llmtap/internal/model"
)

func txt(role, s string) model.Message {
	return model.Message{Role: role, Content: []model.Block{{Type: model.BlockText, Text: s}}}
}

// session builds the cases of one agent-style conversation: each request
// is the one before plus the answer and the next user turn.
func session(firstID int64, system, topic string, turns int) []model.Case {
	var cases []model.Case
	var msgs []model.Message
	for i := range turns {
		if i > 0 {
			msgs = append(msgs, txt(model.RoleAssistant, fmt.Sprintf("%s answer %d", topic, i)))
		}
		msgs = append(msgs, txt(model.RoleUser, fmt.Sprintf("%s question %d", topic, i+1)))
		c := model.Case{ID: firstID + int64(i), Provider: "anthropic", Model: "claude-a"}
		c.Canonical.System = []model.Block{{Type: model.BlockText, Text: system}}
		c.Canonical.Messages = append([]model.Message(nil), msgs...)
		cases = append(cases, c)
	}
	return cases
}

func ids(cases []model.Case) string {
	s := ""
	for _, c := range cases {
		s += fmt.Sprint(c.ID, " ")
	}
	return s
}

// TC-178: successive turns of a conversation are grouped, in turn order,
// and the last turn of each can be picked out (AC11.7.3).
func TestConversationGrouping(t *testing.T) {
	a, b := session(1, "You are helpful.", "parcel", 4), session(5, "You are helpful.", "refund", 4)
	// Interleaved, as two sessions running at once are captured.
	var cases []model.Case
	for i := range 4 {
		cases = append(cases, b[i], a[i])
	}
	single := model.Case{ID: 9, Provider: "anthropic", Canonical: model.Conversation{Messages: []model.Message{txt(model.RoleUser, "one-off")}}}
	cases = append(cases, single)

	groups := Conversations(cases)
	if len(groups) != 3 {
		t.Fatalf("%d groups, want 3", len(groups))
	}
	if ids(groups[0]) != "1 2 3 4 " || ids(groups[1]) != "5 6 7 8 " || ids(groups[2]) != "9 " {
		t.Errorf("groups: %q %q %q", ids(groups[0]), ids(groups[1]), ids(groups[2]))
	}
	// In the order they were given: session b was listed first.
	if got := ids(LastTurns(cases)); got != "8 4 9 " {
		t.Errorf("last turns %q, want 8 4 9", got)
	}

	// The same words under another system prompt, or from another
	// provider, are another conversation.
	other := session(20, "You are terse.", "parcel", 2)
	if n := len(Conversations(append(append([]model.Case(nil), a...), other...))); n != 2 {
		t.Errorf("%d groups across two system prompts, want 2", n)
	}
	// A turn that is missing does not break the chain: turn 4 still
	// follows turn 2.
	if groups := Conversations([]model.Case{a[0], a[1], a[3]}); len(groups) != 1 || ids(groups[0]) != "1 2 4 " {
		t.Errorf("with a gap: %v", groups)
	}
	// A conversation that forks has two last turns in one group.
	fork := a[1]
	fork.ID = 30
	fork.Canonical.Messages = append(append([]model.Message(nil), a[0].Canonical.Messages...), txt(model.RoleAssistant, "another answer"), txt(model.RoleUser, "another question"))
	forked := []model.Case{a[0], a[1], fork}
	if groups := Conversations(forked); len(groups) != 1 || len(groups[0]) != 3 {
		t.Errorf("fork: %v", groups)
	}
	if got := ids(LastTurns(forked)); got != "2 30 " {
		t.Errorf("fork last turns %q", got)
	}
	if Conversations(nil) != nil || LastTurns(nil) != nil {
		t.Error("nothing in, something out")
	}
}

// TC-269: two agents sending the same growing conversation, and one
// agent sending it through two routes, are four conversations: a case
// never continues one from another agent or another route. Selecting the
// last turns of one agent's cases gives that agent's final turns
// (AC15.2.1).
func TestConversationGroupingRespectsAgentsAndRoutes(t *testing.T) {
	as := func(firstID int64, agent, route string) []model.Case {
		cases := session(firstID, "You are careful.", "shared", 3)
		for i := range cases {
			cases[i].Agent, cases[i].Route = agent, route
		}
		return cases
	}
	var all []model.Case
	all = append(all, as(1, "planner", "")...)
	all = append(all, as(11, "scribe", "")...)
	all = append(all, as(21, "keeper", "vault")...)
	all = append(all, as(31, "keeper", "attic")...)

	groups := Conversations(all)
	if len(groups) != 4 {
		t.Fatalf("%d conversations, want 4", len(groups))
	}
	for i, want := range []string{"1 2 3 ", "11 12 13 ", "21 22 23 ", "31 32 33 "} {
		if got := ids(groups[i]); got != want {
			t.Errorf("conversation %d: cases %s, want %s", i, got, want)
		}
	}
	if got := ids(LastTurns(all)); got != "3 13 23 33 " {
		t.Errorf("last turns: %s", got)
	}
	var planner []model.Case
	for _, c := range all {
		if c.Agent == "planner" {
			planner = append(planner, c)
		}
	}
	if got := ids(LastTurns(planner)); got != "3 " {
		t.Errorf("the planner's last turns: %s", got)
	}
	// An earlier turn of one agent with a later turn of another: neither
	// continues the other.
	if got := ids(LastTurns([]model.Case{all[0], all[5]})); got != "1 13 " {
		t.Errorf("turns of two agents: %s", got)
	}
}
