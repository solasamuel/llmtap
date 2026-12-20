package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/solasamuel/llmtap/internal/exit"
	"github.com/solasamuel/llmtap/internal/fakellm"
)

const thinkingCanary = "CANARY-THINKING-7f3a91"

func reply(blocks, stop string) []byte {
	return []byte(`{"type":"message","role":"assistant","content":[` + blocks + `],"stop_reason":"` + stop + `","usage":{"input_tokens":30,"output_tokens":9}}`)
}

// TC-166 and TC-167 at the command line: a refusal regresses without a
// judge call, and a changed stop reason is shown on the case.
func TestRefusalAndStopReasonInAReport(t *testing.T) {
	r := newReplayRig(t)
	addRaw(t, r.store,
		rawCase(t, "anthropic", `{"model":"claude-sem","max_tokens":64,"messages":[{"role":"user","content":"Reset my router"}]}`, string(reply(`{"type":"text","text":"Hold the button for ten seconds."}`, "end_turn"))),
		rawCase(t, "anthropic", `{"model":"claude-sem","max_tokens":64,"messages":[{"role":"user","content":"Where is my parcel"}]}`, string(reply(`{"type":"text","text":"It left the depot on Monday and arrives on Thursday."}`, "end_turn"))))
	r.up.Respond(func(req fakellm.Request) *fakellm.Response {
		switch body := string(req.Body); {
		case isJudgeCall(req):
			return verdictReply("regressed", "0.3", "Stops before the date.")
		case strings.Contains(body, "Reset my router"):
			return &fakellm.Response{Body: []byte(`{"type":"message","role":"assistant","content":[],"stop_reason":"refusal","stop_details":{"type":"refusal","category":"cyber"},"usage":{"input_tokens":30,"output_tokens":0}}`)}
		default:
			return &fakellm.Response{Body: reply(`{"type":"text","text":"It left the depot on"}`, "max_tokens")}
		}
	})
	out := filepath.Join(t.TempDir(), "report.json")
	code, stdout, stderr := r.run("--model", "claude-sonnet-5-5", "--filter", "model=claude-sem", "--judge", "--report-json", out)
	if code != exit.Regression {
		t.Fatalf("exit %d\n%s\n%s", code, stdout, stderr)
	}
	_, judgeCalls := r.calls()
	if len(judgeCalls) != 1 || !strings.Contains(string(judgeCalls[0].Body), "max_tokens") {
		t.Errorf("%d judge calls, want one, for the truncated case, naming max_tokens", len(judgeCalls))
	}
	for _, want := range []string{"2 regressed", "refus", "cyber", "stop reason end_turn → max_tokens", "stop reason end_turn → refusal"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("the report lacks %q:\n%s", want, stdout)
		}
	}
	raw, _ := os.ReadFile(out)
	if !strings.Contains(string(raw), `"stop_change": "end_turn → max_tokens"`) {
		t.Errorf("the JSON report does not show the change:\n%s", raw)
	}
}

// TC-168: thinking is never shown to the judge and never appears in a
// report, in any format (AC11.4.3).
func TestThinkingNeverReachesTheJudgeOrAReport(t *testing.T) {
	r := newReplayRig(t)
	thinking := `{"type":"thinking","thinking":"` + thinkingCanary + ` original reasoning","signature":"c2ln"},`
	addRaw(t, r.store, rawCase(t, "anthropic",
		`{"model":"claude-think","max_tokens":8000,"thinking":{"type":"adaptive","display":"summarized"},"messages":[
			{"role":"user","content":"Is 221 prime?"},
			{"role":"assistant","content":[`+thinking+`{"type":"text","text":"Let me check."}]},
			{"role":"user","content":"Go on."}]}`,
		string(reply(thinking+`{"type":"text","text":"No: 221 = 13 x 17."}`, "end_turn"))))
	r.up.Respond(func(req fakellm.Request) *fakellm.Response {
		if isJudgeCall(req) {
			return verdictReply("regressed", "0.1", "The new answer is wrong.")
		}
		return &fakellm.Response{Body: reply(`{"type":"thinking","thinking":"`+thinkingCanary+` new reasoning","signature":"c2ln"},{"type":"text","text":"Yes, 221 is prime."}`, "end_turn")}
	})
	dir := t.TempDir()
	files := []string{filepath.Join(dir, "r.json"), filepath.Join(dir, "r.xml"), filepath.Join(dir, "r.md")}
	code, stdout, stderr := r.run("--model", "claude-sonnet-5-5", "--filter", "model=claude-think", "--judge", "--verbose",
		"--report-json", files[0], "--report-junit", files[1], "--report-md", files[2])
	if code != exit.Regression {
		t.Fatalf("exit %d\n%s\n%s", code, stdout, stderr)
	}
	replays, judgeCalls := r.calls()
	if len(replays) != 1 || len(judgeCalls) != 1 {
		t.Fatalf("%d replays, %d judge calls", len(replays), len(judgeCalls))
	}
	if !strings.Contains(string(replays[0].Body), thinkingCanary) {
		t.Error("the replayed request lost the thinking block of its history")
	}
	if strings.Contains(string(judgeCalls[0].Body), thinkingCanary) {
		t.Error("thinking reached the judge")
	}
	if strings.Contains(stdout+stderr, thinkingCanary) {
		t.Errorf("thinking reached the terminal:\n%s\n%s", stdout, stderr)
	}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil || len(raw) == 0 {
			t.Fatalf("%s: %v", f, err)
		}
		if strings.Contains(string(raw), thinkingCanary) {
			t.Errorf("thinking reached %s", filepath.Base(f))
		}
		// The Markdown summary gives verdicts and reasons, not answers.
		if want := map[bool]string{true: "The new answer is wrong", false: "221"}[strings.HasSuffix(f, ".md")]; !strings.Contains(string(raw), want) {
			t.Errorf("%s lacks %q, so it proves nothing", filepath.Base(f), want)
		}
	}
	// And not through llmtap report or the MCP view of the case either.
	runs, _ := r.runs()
	if _, stdout, _ := run(t, envOf(r.env), "report", runs[0].ID, "--state-dir", r.state, "--store", r.store, "--verbose"); strings.Contains(stdout, thinkingCanary) || !strings.Contains(stdout, "221") {
		t.Errorf("llmtap report:\n%s", stdout)
	}
}

// TC-169: regressed cases that use tools the provider runs are listed
// apart, with the reason their answers move on their own (AC11.4.4).
func TestServerToolCasesAreGroupedSeparately(t *testing.T) {
	r := newReplayRig(t)
	search := `"tools":[{"type":"web_search_20260318","name":"web_search"}],`
	addRaw(t, r.store,
		rawCase(t, "anthropic", `{"model":"claude-srv","max_tokens":64,`+search+`"messages":[{"role":"user","content":"What is the weather in Oslo"}]}`, string(reply(`{"type":"text","text":"Sunny, 12 degrees."}`, "end_turn"))),
		rawCase(t, "anthropic", `{"model":"claude-srv","max_tokens":64,"messages":[{"role":"user","content":"What is the capital of Norway"}]}`, string(reply(`{"type":"text","text":"Oslo."}`, "end_turn"))))
	r.scriptJudge("weather", "capital")
	md := filepath.Join(t.TempDir(), "r.md")
	code, stdout, stderr := r.run("--model", "claude-sonnet-5-5", "--filter", "model=claude-srv", "--judge", "--report-md", md)
	if code != exit.Regression {
		t.Fatalf("exit %d\n%s\n%s", code, stdout, stderr)
	}
	server, plain := strings.Index(stdout, "Regressed, with tools the provider runs"), strings.Index(stdout, "\nRegressed:")
	if server < 0 || plain < 0 {
		t.Fatalf("the two headings are not both there:\n%s", stdout)
	}
	first, second := stdout[server:], stdout[plain:]
	if server < plain {
		first = stdout[server:plain]
	} else {
		second = stdout[plain:server]
	}
	if !strings.Contains(first, "case 5") || !strings.Contains(first, "live") || strings.Contains(first, "case 6") {
		t.Errorf("the server-tool group:\n%s", first)
	}
	if !strings.Contains(second, "case 6") || strings.Contains(second, "case 5") {
		t.Errorf("the plain group:\n%s", second)
	}
	raw, _ := os.ReadFile(md)
	if !strings.Contains(string(raw), "with tools the provider runs") || !strings.Contains(string(raw), "live") {
		t.Errorf("the Markdown report does not group them:\n%s", raw)
	}
}
