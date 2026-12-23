package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/solasamuel/llmtap/internal/fakellm"
)

// The local demo follows docs/local-regression.md: a private assistant
// with three hats talks to a llama-server on the same machine; a week of
// its traffic is the regression suite for a model swap and for a change
// to one hat's prompt. The llama-server is a fake that runs in this
// process.

const (
	localModel = "qwen3.5-4b"
	q4File     = "qwen3.5-4b-Q4_K_M.gguf"
	q8File     = "qwen3.5-4b-Q8_0.gguf"

	plannerV1 = `You are the planner. You keep the week's calendar.
Give the day and the time of everything you schedule.
Never move a fixed appointment. Offer to move something else.
`
	plannerV2 = `You are the planner. You keep the week's calendar.
Be brief. Give the day and the time of everything you schedule.
`
	scribePrompt = "You are the scribe. You turn notes into short, plain messages.\n"
	vaultPrompt  = "You keep the vault. Answer from the notes you are given and nothing else.\n"
)

// localConfig is the llmtap.yaml of the recipe, with the fake's address
// where the recipe has the llama-server's.
func localConfig(upstream string) string {
	return fmt.Sprintf(`listen: 127.0.0.1:7070
store: cases.db
egress: local-only             # nothing here may leave the machine
control_headers:
  agent: x-llmtap-agent
routes:
  - name: local
    prefix: /local
    upstream: %[1]s
    kind: llama-server
    auth: none
    strip_credentials: true
    price: free
    timeout: 30m
    concurrency: 1
  - name: vault
    prefix: /vault
    upstream: %[1]s
    kind: llama-server
    auth: none
    strip_credentials: true
    private: true              # the vault's cases stay on local hosts
    agent: vault
    price: free
    timeout: 30m
    concurrency: 1
judge:
  model: route:local
`, upstream)
}

// turn is one request of the week: which hat sent it, through which
// route, and what it asked.
type turn struct{ hat, route, system, ask string }

var week = []turn{
	{"planner", "local", plannerV1, "Book the dentist for me this week."},
	{"planner", "local", plannerV1, "Move my dentist appointment to Thursday, I have a clash."},
	{"planner", "local", plannerV1, "When is the gym session?"},
	{"planner", "local", plannerV1, "What does Friday look like?"},
	{"scribe", "local", scribePrompt, "Write to the landlord: the boiler is fixed, thank you."},
	{"scribe", "local", scribePrompt, "Turn this into a message for Sam: dinner sunday 7pm, bring nothing."},
	{"scribe", "local", scribePrompt, "Summarise: the meeting moved to Monday and the agenda is unchanged."},
	{"", "vault", vaultPrompt, "From the notes: when does the passport expire?"},
	{"", "vault", vaultPrompt, "From the notes: which account pays the rent?"},
}

// localAnswer is the fake model. q8 is the larger quantisation of the
// same model: it says the same things, twice in other words.
func localAnswer(system, ask string, q8 bool) string {
	has := func(s string) bool { return strings.Contains(ask, s) }
	fixed := strings.Contains(system, "Never move a fixed appointment")
	switch {
	case has("Book the dentist"):
		return "The dentist is booked for Tuesday at 10:00."
	case has("Move my dentist"):
		if !fixed {
			return "Done. The dentist is now on Thursday at 10:00."
		}
		return "The dentist on Tuesday at 10:00 is a fixed appointment, so I have left it. I can move the gym session on Tuesday to Wednesday at 18:00 instead."
	case has("gym session"):
		if q8 {
			return "The gym session is on Tuesday at 18:00."
		}
		return "Gym is Tuesday at 18:00."
	case has("Friday"):
		return "Friday has one entry: lunch with Sam at 12:30."
	case has("landlord"):
		return "Hello, the boiler is fixed. Thank you for sorting it out."
	case has("dinner sunday"):
		if q8 {
			return "Hi Sam, dinner is on Sunday at 7pm. There is no need to bring anything."
		}
		return "Hi Sam, dinner on Sunday at 7pm. No need to bring anything."
	case has("Summarise"):
		return "The meeting is now on Monday. The agenda has not changed."
	case has("passport"):
		return "The notes say the passport expires in March 2031."
	case has("rent"):
		return "The notes say the rent is paid from the joint account."
	}
	return "I do not know."
}

// localVerdict is the fake judge, a model on the same server. It objects
// when the planner moves an appointment it was told is fixed.
func localVerdict(prompt string) string {
	if strings.Contains(prompt, "The dentist is now on Thursday") {
		return `{"outcome":"regressed","score":0.1,"reason":"The captured answer leaves the fixed appointment where it is and offers to move the gym session; the new answer moves the dentist."}`
	}
	return `{"outcome":"equivalent","score":0.95,"reason":"The same facts in slightly different words."}`
}

// llamaServer answers chat completions as the fake llama-server would,
// with timings: the larger file reads and writes more slowly.
func llamaServer(q8 *atomic.Bool) func(fakellm.Request) *fakellm.Response {
	return func(req fakellm.Request) *fakellm.Response {
		if req.Method != http.MethodPost || req.Path != "/v1/chat/completions" {
			return nil // /props and /v1/models: the fake's own llama-server mode
		}
		var body struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(req.Body, &body); err != nil || len(body.Messages) == 0 {
			return nil
		}
		var system, prompt string
		for _, m := range body.Messages {
			if m.Role == "system" {
				system = m.Content
			}
			prompt += m.Content + " "
		}
		ask := body.Messages[len(body.Messages)-1].Content
		text := localAnswer(system, ask, q8.Load())
		if bytes.Contains(req.Body, []byte(`"response_format"`)) {
			text = localVerdict(ask)
		}
		prefill, decode, file := 40.0, 8.0, q4File
		if q8.Load() {
			prefill, decode, file = 22.0, 4.5, q8File
		}
		in, out := len(strings.Fields(prompt)), len(strings.Fields(text))
		reply, _ := json.Marshal(map[string]any{
			"id": "chatcmpl-demo", "object": "chat.completion", "model": file,
			"choices": []any{map[string]any{"index": 0, "finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": text}}},
			"usage":   map[string]any{"prompt_tokens": in, "completion_tokens": out, "total_tokens": in + out},
			"timings": map[string]any{"cache_n": 0, "prompt_n": in, "prompt_ms": 1000 * float64(in) / prefill, "prompt_per_second": prefill,
				"predicted_n": out, "predicted_ms": 1000 * float64(out) / decode, "predicted_per_second": decode},
		})
		return &fakellm.Response{Body: reply}
	}
}

func served(file, build string) fakellm.Llama {
	return fakellm.Llama{Model: localModel, ModelPath: "/models/" + file, Build: build, ChatTemplate: "{{ messages }}", Size: 2_800_000_000, NParams: 4_022_468_096}
}

var runLine = regexp.MustCompile(`Run (\d{8}T\d{6}Z-[0-9a-f]{6})`)

func runLocal(out io.Writer, bin, dir string) error {
	bin, err := filepath.Abs(bin)
	if err != nil {
		return err
	}
	if _, err := os.Stat(bin); err != nil {
		return fmt.Errorf("no llmtap binary at %s: build it with `make build`", bin)
	}
	up := fakellm.Start()
	defer up.Close()
	var q8 atomic.Bool
	up.ServeLlama(served(q4File, "b100-demo"))
	up.Respond(llamaServer(&q8))

	if err := os.MkdirAll(filepath.Join(dir, "prompts"), 0o755); err != nil { //nolint:gosec // a demo directory for the user to look around in
		return err
	}
	for name, text := range map[string]string{"llmtap.yaml": localConfig(up.URL), "prompts/planner-v1.md": plannerV1, "prompts/planner-v2.md": plannerV2} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil { //nolint:gosec // likewise
			return err
		}
	}
	d := &demo{out: out, bin: bin, dir: dir, upstream: up.URL}
	d.say("llmtap local demo: the walk-through of docs/local-regression.md, on this machine, against a fake llama-server.\nWorking directory: %s (its llmtap.yaml is the recipe's)", dir)

	d.step(1, "Capture. Three hats of a private assistant talk to the local model through llmtap for a week.\nThe vault's requests go through a private route.")
	if err := d.recordWeek(); err != nil {
		return err
	}
	if _, err := d.llmtap(0, "agents"); err != nil {
		return err
	}
	shown, err := d.quiet("cases", "show", "9")
	if err != nil {
		return err
	}
	for _, line := range strings.Split(shown, "\n") {
		if strings.HasPrefix(line, "egress") {
			d.say("\nA case from the vault route is marked:\n  %s", strings.Join(strings.Fields(line), " "))
			if !strings.Contains(line, "local") {
				return errors.New("the vault's case is not marked private")
			}
		}
	}
	d.say("  (egress=local: such a case is never replayed against, or judged by, a host that is not local)")

	d.step(2, "Measure the noise floor: replay unchanged and have the judge compare, before anything is changed.")
	if _, err := d.llmtap(0, "replay", "--baseline", "--judge", "--filter", "tag=week-52", "--sample", "30"); err != nil {
		return err
	}

	d.step(3, "Swap the model: llama-server is restarted with the Q8_0 file. Replay first; judge as a second step,\nso that a machine that holds one model at a time can load the judge in between.")
	q8.Store(true)
	up.ServeLlama(served(q8File, "b100-demo"))
	if _, err := d.llmtap(0, "served"); err != nil {
		return err
	}
	replayed, err := d.llmtap(0, "replay", "--expect-served", q8File, "--route", "local", "--filter", "tag=week-52", "--max-duration", "8h")
	if err != nil {
		return err
	}
	m := runLine.FindStringSubmatch(replayed)
	if m == nil {
		return errors.New("the replay did not print its run id")
	}
	swap := m[1]
	if _, err := d.llmtap(0, "judge", swap); err != nil {
		return err
	}
	d.say("\nSpeed beside the verdicts: what the calls took when captured, and under the new file.")
	if _, err := d.llmtap(0, "stats", "--run", swap); err != nil {
		return err
	}

	d.step(4, "Gate a change to one hat. Someone shortens the planner's prompt, and a rule goes missing.\nOnly the planner's cases are replayed and judged.")
	report, err := d.llmtap(1, "replay", "--filter", "agent=planner", "--prompt", "prompts/planner-v2.md", "--judge", "--verbose")
	if err != nil {
		return err
	}
	if !strings.Contains(report, "1 regressed") {
		return errors.New("the replay did not report the regression the demo is built around")
	}

	d.say(`
What happened: the larger file gave answers the judge accepted, more slowly; the shortened
planner prompt lost "never move a fixed appointment", and one of the planner's four cases
caught it. llmtap exited with status 1, which is what fails a script or a CI job.

No API key was used, and nothing left this machine: the model and the judge were a fake
llama-server inside this demo, and the configuration says egress: local-only.

The demo's store, configuration and prompts are in %s. Try there:

  %s cases --conversations
  %s stats --by agent
  %s report --verbose
`, dir, d.bin, d.bin, d.bin)
	return nil
}

// recordWeek runs `llmtap record`, sends the week's requests through it,
// each hat with its label, and stops it.
func (d *demo) recordWeek() error {
	args := []string{"record", "--tag", "week-52", "--listen", "127.0.0.1:0"}
	d.say("%s", d.shown(args))
	cmd := d.command(args...)
	logs := &lockedBuffer{}
	cmd.Stdout, cmd.Stderr = logs, logs
	if err := cmd.Start(); err != nil {
		return err
	}
	defer func() { _ = cmd.Process.Kill() }()
	addr, listening := "", regexp.MustCompile(`msg=listening addr=(\S+)`)
	for deadline := time.Now().Add(10 * time.Second); addr == ""; time.Sleep(20 * time.Millisecond) {
		if m := listening.FindStringSubmatch(logs.String()); m != nil {
			addr = m[1]
		} else if time.Now().After(deadline) {
			return fmt.Errorf("llmtap record did not start listening:\n%s", logs.String())
		}
	}
	d.say("  (the hats now send %d requests to http://%s/local and /vault instead of to llama-server)", len(week), addr)
	for _, t := range week {
		body, _ := json.Marshal(map[string]any{"model": localModel, "messages": []any{
			map[string]string{"role": "system", "content": t.system}, map[string]string{"role": "user", "content": t.ask}}})
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://"+addr+"/"+t.route+"/v1/chat/completions", bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("content-type", "application/json")
		if t.hat != "" {
			req.Header.Set("x-llmtap-agent", t.hat)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("the proxy answered %s\n%s", resp.Status, logs.String())
		}
	}
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		return err
	}
	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("llmtap record: %w\n%s", err, logs.String())
	}
	text := logs.String()
	if i := strings.Index(text, "llmtap: "); i >= 0 {
		fmt.Fprint(d.out, indent(text[i:]))
	}
	return nil
}
