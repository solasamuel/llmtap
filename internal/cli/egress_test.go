package cli

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/solasamuel/llmtap/internal/exit"
	"github.com/solasamuel/llmtap/internal/fakellm"
	"github.com/solasamuel/llmtap/internal/store"
)

// testNet stands in for the resolver and for the network beyond this
// machine: host names resolve to what the test says, and a connection to
// anything but loopback is counted and never made.
type testNet struct {
	mu      sync.Mutex
	hosts   map[string]string
	lookups map[string]int
	// then gives a host another address once it has been looked up this
	// many times: a name that comes to resolve elsewhere.
	then   map[string]string
	after  map[string]int
	hosted []string // connections that would have left the machine
}

func installNet(t *testing.T, hosts map[string]string) *testNet {
	t.Helper()
	n := &testNet{hosts: hosts, lookups: map[string]int{}, then: map[string]string{}, after: map[string]int{}}
	egressLookup, egressDial = n.lookup, n.dial
	t.Cleanup(func() { egressLookup, egressDial = nil, nil })
	return n
}

func (n *testNet) lookup(_ context.Context, host string) ([]netip.Addr, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.lookups[host]++
	ip, ok := n.hosts[host]
	if !ok {
		return nil, errors.New("no such host")
	}
	if other, moves := n.then[host]; moves && n.lookups[host] > n.after[host] {
		ip = other
	}
	return []netip.Addr{netip.MustParseAddr(ip)}, nil
}

func (n *testNet) dial(ctx context.Context, network, address string) (net.Conn, error) {
	host, _, _ := net.SplitHostPort(address)
	if ip, err := netip.ParseAddr(host); err != nil || !ip.IsLoopback() {
		n.mu.Lock()
		n.hosted = append(n.hosted, address)
		n.mu.Unlock()
		return nil, errors.New("test network: " + address + " is not on this machine")
	}
	var d net.Dialer
	return d.DialContext(ctx, network, address)
}

// moves makes host resolve to ip from now on, after `after` more lookups.
func (n *testNet) moves(host, ip string, after int) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.then[host], n.after[host] = ip, n.lookups[host]+after
}

func (n *testNet) left() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]string(nil), n.hosted...)
}

// named is the fake's URL with a host name in place of its address.
func named(s *fakellm.Server, host string) string {
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(s.URL, "http://"))
	return "http://" + host + ":" + port
}

const publicUpstream = "http://203.0.113.10" // TEST-NET-3: hosted, and nobody's

// runFor is run with a time limit: a command that should have refused to
// start must not hang the test if it starts.
func runFor(t *testing.T, env func(string) (string, bool), args ...string) (int, string, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var out, errb syncBuffer
	code := Run(ctx, args, &out, &errb, env)
	return code, out.String(), errb.String()
}

// TC-263: in local-only mode a hosted route upstream, a hosted replay
// upstream, a hosted judge and the default Claude judge are each a
// configuration error: exit 2, naming the target, before anything is
// sent (AC14.7.2).
func TestLocalOnlyRefusesHostedTargets(t *testing.T) {
	world := installNet(t, map[string]string{"box.test": "127.0.0.1", "cloud.test": "203.0.113.9"})
	local := fakellm.New(t)
	local.ServeLlama(llamaA())
	s := captured(t, local, 2, "")
	dir := t.TempDir()

	// A hosted route upstream: record does not start, by address or by name.
	for _, upstream := range []string{publicUpstream, "http://cloud.test:8080"} {
		cfg := writeConfig(t, "egress: local-only\nroutes:\n  - {name: out, prefix: /out, upstream: \""+upstream+"\", auth: none}\n")
		code, _, stderr := runFor(t, noEnv, "record", "--config", cfg, "--store", filepath.Join(dir, "x.db"), "--state-dir", filepath.Join(dir, "state"), "--listen", "127.0.0.1:0")
		if code != exit.Usage || !strings.Contains(stderr, "local-only") || !strings.Contains(stderr, "out") || !strings.Contains(stderr, strings.TrimPrefix(strings.TrimSuffix(upstream, ":8080"), "http://")) {
			t.Errorf("record with a hosted upstream %s: exit %d\n%s", upstream, code, stderr)
		}
		if strings.Contains(stderr, "listening") {
			t.Errorf("record started with a hosted upstream %s", upstream)
		}
	}

	localOnly := writeConfig(t, "egress: local-only\n"+llamaConfig(local, ""))
	replay := func(config string, env map[string]string, more ...string) (int, string, string) {
		return runFor(t, envOf(env), append([]string{"replay", "--config", config, "--store", s.store, "--state-dir", s.state, "--baseline"}, more...)...)
	}
	// The same cases replay locally in the mode.
	if code, _, stderr := replay(localOnly, nil); code != exit.OK {
		t.Fatalf("a local replay in local-only mode: exit %d\n%s", code, stderr)
	}

	// A hosted replay upstream.
	noRoutes := writeConfig(t, "egress: local-only\n")
	code, _, stderr := runFor(t, envOf(map[string]string{"OPENAI_API_KEY": replayOpenAIKey}), "replay", "--config", noRoutes, "--store", s.store, "--state-dir", s.state, "--baseline", "--replay-upstream", publicUpstream)
	if code != exit.Usage || !strings.Contains(stderr, "local-only") || !strings.Contains(stderr, "203.0.113.10") {
		t.Errorf("a hosted replay upstream: exit %d\n%s", code, stderr)
	}
	// No route and no replay upstream: the provider's own API is hosted.
	code, _, stderr = runFor(t, envOf(map[string]string{"OPENAI_API_KEY": replayOpenAIKey}), "replay", "--config", noRoutes, "--store", s.store, "--state-dir", s.state, "--baseline")
	if code != exit.Usage || !strings.Contains(stderr, "local-only") || !strings.Contains(stderr, "api.openai.com") {
		t.Errorf("the provider's own API: exit %d\n%s", code, stderr)
	}

	// A hosted judge, named or not.
	key := map[string]string{"ANTHROPIC_API_KEY": replayAnthropicKey}
	code, _, stderr = replay(localOnly, key, "--judge", "--judge-model", "anthropic:claude-sonnet-5-5")
	if code != exit.Usage || !strings.Contains(stderr, "local-only") || !strings.Contains(stderr, "anthropic:claude-sonnet-5-5") || !strings.Contains(stderr, "api.anthropic.com") {
		t.Errorf("a hosted judge: exit %d\n%s", code, stderr)
	}
	for _, env := range []map[string]string{key, nil} {
		code, _, stderr = replay(localOnly, env, "--judge")
		if code != exit.Usage || !strings.Contains(stderr, "local-only") || !strings.Contains(stderr, "default") || !strings.Contains(stderr, "claude-haiku-5-5") || !strings.Contains(stderr, "route:") {
			t.Errorf("the default judge: exit %d\n%s", code, stderr)
		}
	}
	// judge-check and judge are held to the same rule.
	code, _, stderr = runFor(t, envOf(key), "judge-check", "--config", localOnly, "--state-dir", s.state)
	if code != exit.Usage || !strings.Contains(stderr, "local-only") {
		t.Errorf("judge-check with the default judge: exit %d\n%s", code, stderr)
	}
	// A judge on the local route is fine.
	local.Respond(func(req fakellm.Request) *fakellm.Response {
		if !isJudgeCall(req) {
			return nil
		}
		return chatVerdict("equivalent", "0.9", "Same meaning.")
	})
	serve(local, llamaA(), "A different answer this time.")
	before := len(local.Requests())
	if code, _, stderr := replay(localOnly, nil, "--judge", "--judge-model", "route:local"); code != exit.OK {
		t.Errorf("a local judge in local-only mode: exit %d\n%s", code, stderr)
	}
	if len(local.Requests()) == before {
		t.Error("the local replay sent nothing")
	}
	if left := world.left(); len(left) != 0 {
		t.Errorf("connections were attempted beyond this machine: %v", left)
	}
}

// TC-262 and TC-265: the check is made when a connection is dialled. A
// route whose host resolved to this machine at start-up and resolves to
// a hosted address later is refused then: during record the client gets
// 502, and during replay the case fails with kind egress_refused. Each
// refusal is logged with the route and the host only, and counted; what
// the request said is not in the logs; no connection is attempted beyond
// this machine (AC14.7.1, AC14.7.4).
func TestLocalOnlyRefusesAtDialTime(t *testing.T) {
	world := installNet(t, map[string]string{"box.test": "127.0.0.1"})
	local := fakellm.New(t)
	canary := "LLMTAP-LEAKTEST-" + "9f3b2c7a1d5e"
	config := fmt.Sprintf("egress: local-only\nroutes:\n  - {name: local, prefix: /local, upstream: %q, auth: none}\n", named(local, "box.test"))
	s := startRouted(t, config, nil)
	ask := func(q string) int {
		return s.post("/local/v1/chat/completions", fmt.Sprintf(`{"model":"qwen-local","messages":[{"role":"user","content":%q}]}`, q), nil)
	}
	// By name, to this machine: the guarded dialler lets it through.
	if code := ask("first " + canary); code != 200 {
		t.Fatalf("a local upstream by name: status %d\n%s", code, s.stderr.String())
	}
	s.settle(1)

	// The name moves. Idle connections to the old address are not reused
	// for the test: record is restarted, and the name moves after the
	// start-up check has seen it.
	s.stop()
	world.moves("box.test", "203.0.113.9", 1)
	again := startRoutedIn(t, s, config)
	if code := again.post("/local/v1/chat/completions", `{"model":"qwen-local","messages":[{"role":"user","content":"second `+canary+`"}]}`, nil); code != 502 {
		t.Errorf("a route that now resolves to a hosted address: status %d, want 502", code)
	}
	summary := again.stop()
	if !regexp.MustCompile(`egress_refused 1\b`).MatchString(summary) {
		t.Errorf("the refusal is not counted:\n%s", summary)
	}
	logged := ""
	for _, line := range strings.Split(summary, "\n") {
		if strings.Contains(line, "egress refused") {
			logged = line
		}
	}
	if !strings.Contains(logged, `"route":"local"`) || !strings.Contains(logged, `"host":"box.test"`) {
		t.Errorf("the refusal is not logged with its route and host:\n%s", summary)
	}
	if strings.Contains(summary, canary) || strings.Contains(s.stderr.String(), canary) {
		t.Error("the content of a request is in the logs")
	}
	if len(local.Requests()) != 1 {
		t.Errorf("%d requests reached the upstream, want 1", len(local.Requests()))
	}

	// Replay: the pre-flight sees a local address, the dial a hosted one.
	world.moves("box.test", "203.0.113.9", 1)
	code, stdout, stderr := run(t, noEnv, "replay", "--config", s.config, "--store", s.store, "--state-dir", s.state, "--baseline", "--log-format", "json")
	if code != exit.Runtime {
		t.Fatalf("replay: exit %d, want 3\n%s\n%s", code, stdout, stderr)
	}
	rig := &replayRig{t: t, state: s.state}
	_, results := rig.last()
	if len(results) != 1 || results[0].ErrorKind != "egress_refused" {
		t.Errorf("results: %+v", results)
	}
	if !strings.Contains(stdout, "egress_refused") || !strings.Contains(stderr, "egress refused") || !strings.Contains(stderr, `"host":"box.test"`) || !strings.Contains(stderr, `"route":"local"`) || strings.Contains(stderr+stdout, canary) {
		t.Errorf("stdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
	if len(local.Requests()) != 1 {
		t.Errorf("the replay reached the upstream")
	}
	if left := world.left(); len(left) != 0 {
		t.Errorf("connections were attempted beyond this machine: %v", left)
	}
}

// AC14.7.1: a judge call refused when it is dialled is that case's judge
// error, and says egress_refused; the answers are kept.
func TestLocalOnlyRefusesAJudgeAtDialTime(t *testing.T) {
	world := installNet(t, map[string]string{"judge.test": "127.0.0.1"})
	local := fakellm.New(t)
	config := fmt.Sprintf("egress: local-only\nroutes:\n  - {name: local, prefix: /local, upstream: %q, auth: none}\n  - {name: judge, prefix: /judge, upstream: %q, auth: none}\n", local.URL, named(local, "judge.test"))
	s := startRouted(t, config, nil)
	if code := s.post("/local/v1/chat/completions", `{"model":"qwen-local","messages":[{"role":"user","content":"one"}]}`, nil); code != 200 {
		t.Fatalf("status %d", code)
	}
	s.settle(1)
	s.stop()
	sent := len(local.Requests())

	// The replayed answer differs from the captured one, so the judge
	// is asked. The pre-flight sees a local address, the dial a hosted one.
	local.Respond(judgeScript())
	world.moves("judge.test", "203.0.113.9", 1)
	code, stdout, stderr := runFor(t, noEnv, "replay", "--config", s.config, "--store", s.store, "--state-dir", s.state, "--baseline", "--judge", "--judge-model", "route:judge/qwen-local", "--log-format", "json")
	if code != exit.Runtime {
		t.Fatalf("exit %d, want 3\n%s\n%s", code, stdout, stderr)
	}
	rig := &replayRig{t: t, state: s.state}
	stored, results := rig.last()
	if len(results) != 1 || results[0].Status != store.ResultOK {
		t.Fatalf("results: %+v", results)
	}
	verdicts := rig.verdicts(stored.ID)
	if v := verdicts[results[0].CaseID]; v.Status != store.VerdictJudgeError || !strings.Contains(v.Reason, "egress_refused") {
		t.Errorf("verdicts: %+v", verdicts)
	}
	if !strings.Contains(stderr, "egress refused") || !strings.Contains(stderr, `"route":"judge"`) || !strings.Contains(stderr, `"host":"judge.test"`) {
		t.Errorf("the refusal is not logged with its route and host:\n%s", stderr)
	}
	if got := len(local.Requests()) - sent; got != 1 {
		t.Errorf("%d requests reached the server, want the replayed case alone", got)
	}
	if left := world.left(); len(left) != 0 {
		t.Errorf("connections were attempted beyond this machine: %v", left)
	}
}

// startRoutedIn runs record again over the store and state of an earlier
// session.
func startRoutedIn(t *testing.T, earlier *routedSession, config string) *routedSession {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r := &recording{t: t, cancel: cancel, done: make(chan int, 1), stderr: &syncBuffer{}, store: earlier.store}
	s := &routedSession{recording: r, config: writeConfig(t, config), state: earlier.state}
	args := []string{"record", "--config", s.config, "--store", r.store, "--state-dir", s.state, "--listen", "127.0.0.1:0", "--log-format", "json"}
	go func() { r.done <- Run(ctx, args, &syncBuffer{}, r.stderr, noEnv) }()
	waitListening(t, r.stderr)
	r.addr = listeningAddr(t, r.stderr.String())
	t.Cleanup(func() { cancel() })
	return s
}

// TC-264: cases captured through a private route are marked egress=local
// and, whatever the mode, are never replayed against or judged by a
// hosted host: replay exits 2 before any request and says how many cases
// are affected. Export and import keep the marker (AC14.7.3).
func TestPrivateCasesStayPrivate(t *testing.T) {
	world := installNet(t, nil)
	local := fakellm.New(t)
	config := fmt.Sprintf(`routes:
  - {name: vault, prefix: /vault, upstream: %q, auth: none, private: true}
  - {name: open, prefix: /open, upstream: %q, auth: none}
  - {name: pub, prefix: /pub, upstream: %q, auth: none}
`, local.URL, local.URL, publicUpstream)
	s := startRouted(t, config, nil)
	for i, path := range []string{"/vault", "/vault", "/open"} {
		body := fmt.Sprintf(`{"model":"qwen-local","messages":[{"role":"user","content":"note %d"}]}`, i+1)
		if code := s.post(path+"/v1/chat/completions", body, nil); code != 200 {
			t.Fatalf("status %d", code)
		}
		s.settle(i + 1)
	}
	s.stop()
	marks := func(store string) (local int) {
		for _, c := range casesJSON(t, store) {
			if c["egress"] == "local" {
				local++
			}
		}
		return local
	}
	if marks(s.store) != 2 {
		t.Fatalf("%d cases marked egress=local, want 2", marks(s.store))
	}
	sent := len(local.Requests())
	replay := func(env map[string]string, more ...string) (int, string, string) {
		return runFor(t, envOf(env), append([]string{"replay", "--config", s.config, "--store", s.store, "--state-dir", s.state, "--baseline"}, more...)...)
	}
	code, _, stderr := replay(nil, "--route", "pub")
	if code != exit.Usage || !strings.Contains(stderr, "2 ") || !strings.Contains(stderr, "private") || !strings.Contains(stderr, "pub") || !strings.Contains(stderr, "203.0.113.10") {
		t.Errorf("private cases to a hosted route: exit %d\n%s", code, stderr)
	}
	code, _, stderr = replay(map[string]string{"ANTHROPIC_API_KEY": replayAnthropicKey}, "--judge", "--judge-model", "anthropic:claude-haiku-5-5")
	if code != exit.Usage || !strings.Contains(stderr, "2 ") || !strings.Contains(stderr, "private") || !strings.Contains(stderr, "anthropic:claude-haiku-5-5") {
		t.Errorf("private cases to a hosted judge: exit %d\n%s", code, stderr)
	}
	if len(local.Requests()) != sent {
		t.Errorf("%d requests were sent before the refusals", len(local.Requests())-sent)
	}
	if runs, _ := (&replayRig{t: t, state: s.state}).runs(); len(runs) != 0 {
		t.Errorf("the refusals left %d runs", len(runs))
	}
	// Where they came from, they can go again.
	if code, _, stderr := replay(nil); code != exit.OK {
		t.Errorf("private cases back to their own route: exit %d\n%s", code, stderr)
	}
	// The answers of that run are no more to be judged by a hosted judge
	// than the cases were, and a dry run says the same as the real one.
	stored, _ := (&replayRig{t: t, state: s.state}).last()
	sent = len(local.Requests())
	code, _, stderr = runFor(t, envOf(map[string]string{"ANTHROPIC_API_KEY": replayAnthropicKey}), "judge", stored.ID, "--config", s.config, "--store", s.store, "--state-dir", s.state, "--judge-model", "anthropic:claude-haiku-5-5")
	if code != exit.Usage || !strings.Contains(stderr, "private") || !strings.Contains(stderr, "anthropic:claude-haiku-5-5") {
		t.Errorf("judging a run of private cases with a hosted judge: exit %d\n%s", code, stderr)
	}
	if code, _, stderr = replay(nil, "--route", "pub", "--dry-run"); code != exit.Usage || !strings.Contains(stderr, "private") {
		t.Errorf("a dry run of private cases to a hosted route: exit %d\n%s", code, stderr)
	}
	if len(local.Requests()) != sent {
		t.Errorf("%d requests were sent before the refusals", len(local.Requests())-sent)
	}

	fixtures := filepath.Join(t.TempDir(), "cases.jsonl")
	if code, _, stderr := run(t, noEnv, "export", "--store", s.store, "--state-dir", s.state, "-o", fixtures); code != exit.OK {
		t.Fatalf("export: exit %d\n%s", code, stderr)
	}
	lines, err := os.ReadFile(fixtures)
	if err != nil || strings.Count(string(lines), `"egress":"local"`) != 2 {
		t.Fatalf("exported lines with the marker: %v\n%s", err, lines)
	}
	other := filepath.Join(t.TempDir(), "other.db")
	if code, _, stderr := run(t, noEnv, "import", "--store", other, "--state-dir", s.state, fixtures); code != exit.OK {
		t.Fatalf("import: exit %d\n%s", code, stderr)
	}
	if marks(other) != 2 {
		t.Errorf("%d imported cases keep the marker, want 2", marks(other))
	}
	// An imported private case is as private as it was.
	code, _, stderr = runFor(t, noEnv, "replay", "--config", s.config, "--store", other, "--state-dir", s.state, "--baseline", "--route", "pub")
	if code != exit.Usage || !strings.Contains(stderr, "private") {
		t.Errorf("imported private cases to a hosted route: exit %d\n%s", code, stderr)
	}
	if left := world.left(); len(left) != 0 {
		t.Errorf("connections were attempted beyond this machine: %v", left)
	}
}
