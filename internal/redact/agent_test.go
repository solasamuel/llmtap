package redact_test

import (
	"testing"

	"github.com/solasamuel/llmtap/internal/model"
)

const (
	agentReq  = `{"model":"qwen-local","messages":[{"role":"user","content":"plan the week"}]}`
	agentResp = `{"id":"c1","object":"chat.completion","model":"qwen-local","choices":[{"index":0,"message":{"role":"assistant","content":"Done."},"finish_reason":"stop"}],"usage":{"prompt_tokens":4,"completion_tokens":1,"total_tokens":5}}`
	// What the release before agent labels computed for agentReq.
	hashBeforeAgents = "bcfc1a8c73222739557a766716278db6887142510fca9ff09b5a0f87d33312a6"
)

func agentCase(t *testing.T, agent string) model.Case {
	t.Helper()
	c := captured(t, "openai", agentReq, agentResp)
	c.Endpoint, c.Agent = "/v1/chat/completions", agent
	return c
}

// TC-267: the agent is part of the request hash only when it is set, so
// every hash computed before agents existed stands, and one request from
// two agents has two hashes (AC15.1.2).
func TestAgentIsInTheHashOnlyWhenSet(t *testing.T) {
	e := engine(t)
	hash := func(agent string) string {
		r, err := e.Apply(agentCase(t, agent))
		if err != nil {
			t.Fatal(err)
		}
		if got := r.Case().Agent; got != agent {
			t.Errorf("agent %q stored as %q", agent, got)
		}
		return r.Case().RequestHash
	}
	none, planner, scribe := hash(""), hash("planner"), hash("scribe")
	if none != hashBeforeAgents {
		t.Errorf("the hash of a request without an agent changed: %s", none)
	}
	if none == planner || none == scribe || planner == scribe {
		t.Errorf("hashes: none %s, planner %s, scribe %s", none, planner, scribe)
	}
	if hash("planner") != planner {
		t.Error("the same agent gives two hashes")
	}
}

// AC15.1.1: a label that is not a label, or that a detector matches, is
// never stored: a case carrying one is refused, wherever it came from.
func TestACaseWithABadAgentIsRefused(t *testing.T) {
	e := engine(t)
	for _, agent := range []string{"two words", apiKey, "ada@example.com"} {
		if _, err := e.Apply(agentCase(t, agent)); err == nil {
			t.Errorf("a case with the agent %q was accepted", agent)
		}
	}
}
