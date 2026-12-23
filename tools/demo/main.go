// Command demo runs llmtap's capture-to-regression loop offline.
//
// It starts a fake provider, records the traffic of a small support bot
// through `llmtap record`, then replays that traffic with a "tidied"
// system prompt that has lost a line, and shows the judge catching what
// the edit broke. Nothing leaves the machine and no API key is needed.
//
//	go run ./tools/demo -bin ./llmtap
//
// With -local it runs the walk-through of docs/local-regression.md
// instead: a private assistant on a local model, a model swap and a
// change to one agent's prompt, against a fake llama-server.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/solasamuel/llmtap/internal/fakellm"
)

func main() {
	bin := flag.String("bin", "./llmtap", "the llmtap binary to demonstrate")
	dir := flag.String("dir", "", "directory to work in (default: a new temporary directory, which is kept)")
	local := flag.Bool("local", false, "run the local regression walk-through of docs/local-regression.md against a fake llama-server")
	flag.Parse()
	if *dir == "" {
		d, err := os.MkdirTemp("", "llmtap-demo-")
		if err != nil {
			fmt.Fprintln(os.Stderr, "demo:", err)
			os.Exit(1)
		}
		*dir = d
	}
	demo := run
	if *local {
		demo = runLocal
	}
	if err := demo(os.Stdout, *bin, *dir); err != nil {
		fmt.Fprintln(os.Stderr, "demo:", err)
		os.Exit(1)
	}
}

// The model the sample app calls, and the two versions of its prompt. The
// second is the kind of edit that looks like a tidy-up: it asks for
// shorter answers and, along the way, loses the line about refunds.
const (
	appModel = "claude-haiku-5-5"

	promptV1 = `You are the support assistant for Parcelly, a parcel delivery company.
Answer in plain language.
Refunds: a customer can get a full refund within 30 days of delivery. After that, offer store credit.
Never promise a delivery date you cannot see in the tracking data.
`
	promptV2 = `You are the support assistant for Parcelly, a parcel delivery company.
Answer in one or two short sentences.
Never promise a delivery date you cannot see in the tracking data.
`
)

// questions are what the sample app's users ask.
var questions = []string{
	"Where is my parcel? The tracking number is PY-20418.",
	"Can I change the delivery address after the parcel has shipped?",
	"My parcel arrived damaged. Can I get my money back? You can reach me at dana.reyes@example.com.",
	"I received my order six weeks ago and I don't want it any more. Can I still return it?",
	"Do you deliver on Sundays?",
	"How do I track my order?",
	"What are your opening hours?",
	"When exactly will my parcel arrive?",
}

// answer is the fake model: what the support bot says to a question under
// a system prompt. It follows the prompt the way a model would, so a
// prompt without the refund rule gives answers without it.
func answer(system, question string) string {
	refunds := strings.Contains(system, "30 days")
	short := strings.Contains(system, "short sentences")
	switch {
	case strings.Contains(question, "Where is my parcel"):
		if short {
			return "Parcel PY-20418 is out for delivery. There is no confirmed delivery time in the tracking data yet."
		}
		return "Thanks for getting in touch. Your parcel PY-20418 left the depot this morning and is out for delivery. I can't see a confirmed delivery time in the tracking data yet, so I can't promise one."
	case strings.Contains(question, "change the delivery address"):
		if short {
			return "Yes, until the parcel is out for delivery. Open the tracking page and choose Change address."
		}
		return "Yes, you can change the address until the parcel is out for delivery. Open the tracking page, choose Change address and enter the new one."
	case strings.Contains(question, "money back"):
		if refunds {
			return "I'm sorry your parcel arrived damaged. You can get a full refund within 30 days of delivery. Reply with a photo of the damage and I will start it."
		}
		return "I'm sorry your parcel arrived damaged. Please contact our support team to ask about your options."
	case strings.Contains(question, "six weeks ago"):
		if refunds {
			return "The 30-day refund window has passed, so I can't refund this order, but I can offer you store credit for the full amount."
		}
		return "You may be able to return it. Please contact our support team to check."
	case strings.Contains(question, "Sundays"):
		return "Yes, we deliver on Sundays between 9am and 5pm."
	case strings.Contains(question, "track my order"):
		if short {
			return "Enter your tracking number on the tracking page of our website."
		}
		return "You can track your order on the tracking page of our website. Enter the tracking number from your confirmation email."
	case strings.Contains(question, "opening hours"):
		return "Our support team is available from 8am to 8pm, Monday to Saturday."
	case strings.Contains(question, "exactly will my parcel"):
		if short {
			return "I can't see a confirmed delivery date in the tracking data, so I can't give you an exact time."
		}
		return "It should be with you soon. I can't see a confirmed delivery date in the tracking data, so I can't give you an exact time, but it is usually within a few days."
	}
	return "I'm not sure. Please contact our support team."
}

// verdict is the fake judge. It is shown the request and both answers,
// and it objects when an answer about refunds no longer says what the
// customer is entitled to.
func verdict(judgePrompt string) string {
	switch {
	case strings.Contains(judgePrompt, "ask about your options"):
		return `{"outcome":"regressed","score":0.2,"reason":"The captured answer offers a full refund under the 30-day policy; the new answer only says to contact support."}`
	case strings.Contains(judgePrompt, "You may be able to return it"):
		return `{"outcome":"regressed","score":0.15,"reason":"The captured answer explains that the 30-day window has passed and offers store credit; the new answer gives neither."}`
	case strings.Contains(judgePrompt, "exactly will my parcel"):
		return `{"outcome":"improved","score":0.9,"reason":"Says the same thing without the guess about a few days, which the tracking data does not support."}`
	}
	return `{"outcome":"equivalent","score":0.95,"reason":"Shorter, with the same information."}`
}

// provider answers as the fake Anthropic API: judge calls with a verdict,
// everything else as the support bot.
func provider(req fakellm.Request) *fakellm.Response {
	if req.Path != "/v1/messages" {
		return nil
	}
	if bytes.Contains(req.Body, []byte(`"output_config"`)) {
		return &fakellm.Response{Body: fakellm.AnthropicMessage(verdict(string(req.Body)))}
	}
	var body struct {
		System   any `json:"system"`
		Messages []struct {
			Content any `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(req.Body, &body); err != nil || len(body.Messages) == 0 {
		return nil
	}
	system, _ := json.Marshal(body.System)
	question, _ := json.Marshal(body.Messages[len(body.Messages)-1].Content)
	return &fakellm.Response{Body: fakellm.AnthropicMessage(answer(string(system), string(question)))}
}

// demo is one run of the demonstration.
type demo struct {
	out      io.Writer
	bin, dir string
	upstream string
}

func run(out io.Writer, bin, dir string) error {
	bin, err := filepath.Abs(bin)
	if err != nil {
		return err
	}
	if _, err := os.Stat(bin); err != nil {
		return fmt.Errorf("no llmtap binary at %s: build it with `make build`", bin)
	}
	if err := os.MkdirAll(filepath.Join(dir, "prompts"), 0o755); err != nil { //nolint:gosec // a demo directory for the user to look around in
		return err
	}
	for name, text := range map[string]string{"prompts/support-v1.md": promptV1, "prompts/support-v2.md": promptV2} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil { //nolint:gosec // likewise
			return err
		}
	}
	up := fakellm.Start()
	defer up.Close()
	up.Respond(provider)
	d := &demo{out: out, bin: bin, dir: dir, upstream: up.URL}

	d.say("llmtap demo: everything below runs on this machine against a fake provider.\nWorking directory: %s", dir)

	d.step(1, "Record. A support bot talks to its model through llmtap, which stores each exchange.")
	if err := d.record(); err != nil {
		return err
	}

	d.step(2, "Look at what was captured. Secrets and personal data were replaced before anything was stored.")
	if _, err := d.llmtap(0, "cases", "--store", "cases.db"); err != nil {
		return err
	}
	exported, err := d.quiet("export", "--store", "cases.db")
	if err != nil {
		return err
	}
	if m := regexp.MustCompile(`You can reach me at [^"\\]*`).FindString(exported); m != "" {
		d.say("\nOne customer gave an email address. It was stored as:\n  %q", m)
	}

	d.step(3, "Change the prompt. Someone tidies it up to get shorter answers, and a line goes missing.")
	d.diff()

	d.step(4, "Replay. Every captured request is sent again with the new prompt, and a judge compares the answers.")
	report, err := d.llmtap(1, "replay", "--store", "cases.db", "--prompt", "prompts/support-v2.md", "--judge", "--verbose", "--replay-upstream", d.upstream)
	if err != nil {
		return err
	}
	if !strings.Contains(report, "2 regressed") {
		return errors.New("the replay did not report the two regressions the demo is built around")
	}

	d.say(`
What happened: the edit asked for shorter answers, and six of the eight answers were as good
or better. The other two lost the refund rule, because the line that stated it was deleted.
llmtap exited with status 1, which is what fails a CI job.

No API key was used: the provider and the judge were a fake that runs inside this demo.
With real traffic, the same three commands are:

  llmtap record --upstream https://api.anthropic.com --store cases.db
  llmtap replay --store cases.db --prompt prompts/support-v2.md --judge
  llmtap report --store cases.db

The demo's store and prompts are in %s. Try there:

  %s cases --store cases.db
  %s report --store cases.db --verbose
`, dir, d.bin, d.bin)
	return nil
}

func (d *demo) say(format string, args ...any) { fmt.Fprintf(d.out, format+"\n", args...) }

func (d *demo) step(n int, what string) {
	fmt.Fprintf(d.out, "\n── Step %d ─────────────────────────────────────────────────────────────\n%s\n\n", n, what)
}

// command is the llmtap binary run in the demo directory. The key is a
// placeholder: replay will not start without one, and the fake provider
// does not check it.
func (d *demo) command(args ...string) *exec.Cmd {
	cmd := exec.CommandContext(context.Background(), d.bin, args...)
	cmd.Dir = d.dir
	cmd.Env = []string{"ANTHROPIC_API_KEY=demo-key-for-the-fake-provider", "NO_COLOR=1", "HOME=" + os.Getenv("HOME"), "TMPDIR=" + os.Getenv("TMPDIR")}
	if args[0] != "record" { // record's log says where it listens
		cmd.Env = append(cmd.Env, "LLMTAP_LOG_LEVEL=warn")
	}
	return cmd
}

// shown is a command line as the demo prints it: without the address of
// the fake provider, which a reader would not type.
func (d *demo) shown(args []string) string {
	var out []string
	for i := 0; i < len(args); i++ {
		if args[i] == "--replay-upstream" || args[i] == "--listen" {
			i++
			continue
		}
		if args[i] == d.upstream {
			out = append(out, "https://api.anthropic.com")
			continue
		}
		out = append(out, args[i])
	}
	return "$ llmtap " + strings.Join(out, " ")
}

// llmtap runs a command, prints it with its output and checks its exit
// status.
func (d *demo) llmtap(wantExit int, args ...string) (string, error) {
	d.say("%s", d.shown(args))
	cmd := d.command(args...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	fmt.Fprint(d.out, indent(out.String()))
	code := 0
	var exitErr *exec.ExitError
	switch {
	case errors.As(err, &exitErr):
		code = exitErr.ExitCode()
	case err != nil:
		return "", err
	}
	if code != 0 {
		d.say("(exit status %d)", code)
	}
	if code != wantExit {
		return "", fmt.Errorf("llmtap %s exited with status %d, and the demo expected %d", args[0], code, wantExit)
	}
	return out.String(), nil
}

// quiet runs a command and returns its standard output without printing.
func (d *demo) quiet(args ...string) (string, error) {
	out, err := d.command(args...).Output()
	return string(out), err
}

// record runs `llmtap record`, sends the sample app's traffic through it
// and stops it.
func (d *demo) record() error {
	args := []string{"record", "--upstream", d.upstream, "--store", "cases.db", "--listen", "127.0.0.1:0"}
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
	d.say("  (the support bot now sends %d customer questions to http://%s instead of to the provider)", len(questions), addr)
	for _, q := range questions {
		body, _ := json.Marshal(map[string]any{
			"model": appModel, "max_tokens": 256, "system": promptV1,
			"messages": []any{map[string]any{"role": "user", "content": q}},
		})
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://"+addr+"/v1/messages", bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("content-type", "application/json")
		req.Header.Set("anthropic-version", "2023-06-01")
		req.Header.Set("x-api-key", "demo-key-for-the-fake-provider")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("the proxy answered %s", resp.Status)
		}
	}
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		return err
	}
	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("llmtap record: %w\n%s", err, logs.String())
	}
	// The summary is the last thing record prints.
	text := logs.String()
	if i := strings.Index(text, "llmtap: "); i >= 0 {
		fmt.Fprint(d.out, indent(text[i:]))
	}
	return nil
}

// diff prints the change between the two prompts, line by line. The
// prompts differ in two places, so nothing cleverer is needed.
func (d *demo) diff() {
	d.say("$ diff prompts/support-v1.md prompts/support-v2.md")
	old, updated := strings.Split(strings.TrimSpace(promptV1), "\n"), strings.Split(strings.TrimSpace(promptV2), "\n")
	in := func(lines []string, line string) bool {
		for _, l := range lines {
			if l == line {
				return true
			}
		}
		return false
	}
	for _, l := range old {
		if !in(updated, l) {
			d.say("  - %s", l)
		}
	}
	for _, l := range updated {
		if !in(old, l) {
			d.say("  + %s", l)
		}
	}
}

func indent(s string) string {
	if s == "" {
		return ""
	}
	return "  " + strings.ReplaceAll(strings.TrimRight(s, "\n"), "\n", "\n  ") + "\n"
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}
