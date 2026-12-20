package mcpserver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// fakeBackend records what the tools ask of it and answers as scripted.
type fakeBackend struct {
	mu      sync.Mutex
	replays []ReplayInput
	lists   []CasesInput

	replay func(ctx context.Context, in ReplayInput, progress func(done, total int)) (ReplayOutput, error)
	cases  func(ctx context.Context, in CasesInput) (CasesOutput, error)
}

func (f *fakeBackend) Replay(ctx context.Context, in ReplayInput, progress func(done, total int)) (ReplayOutput, error) {
	f.mu.Lock()
	f.replays = append(f.replays, in)
	f.mu.Unlock()
	if f.replay != nil {
		return f.replay(ctx, in, progress)
	}
	return ReplayOutput{RunID: "run-1", Status: "complete", Verdict: VerdictPass, Summary: "passed"}, nil
}

func (f *fakeBackend) Cases(ctx context.Context, in CasesInput) (CasesOutput, error) {
	f.mu.Lock()
	f.lists = append(f.lists, in)
	f.mu.Unlock()
	if f.cases != nil {
		return f.cases(ctx, in)
	}
	return CasesOutput{}, nil
}

func (f *fakeBackend) lastReplay(t *testing.T) ReplayInput {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.replays) == 0 {
		t.Fatal("the backend was not asked to replay")
	}
	return f.replays[len(f.replays)-1]
}

func (f *fakeBackend) lastList(t *testing.T) CasesInput {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.lists) == 0 {
		t.Fatal("the backend was not asked for cases")
	}
	return f.lists[len(f.lists)-1]
}

// connect serves b over an in-memory transport and returns a client session.
func connect(t *testing.T, b Backend, o Options, co *mcp.ClientOptions) *mcp.ClientSession {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	st, ct := mcp.NewInMemoryTransports()
	served := make(chan struct{})
	server := New(b, o)
	ss, err := server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = ss.Wait(); close(served) }()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, co).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cs.Close()
		cancel()
		<-served
	})
	return cs
}

func call(t *testing.T, cs *mcp.ClientSession, tool string, args any) *mcp.CallToolResult {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("%s: protocol error, want a tool result: %v", tool, err)
	}
	return res
}

func text(res *mcp.CallToolResult) string {
	var parts []string
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			parts = append(parts, tc.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// structured decodes a result's structured content into v.
func structured(t *testing.T, res *mcp.CallToolResult, v any) {
	t.Helper()
	if res.IsError {
		t.Fatalf("an error result: %s", text(res))
	}
	data, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, v); err != nil {
		t.Fatalf("structured content %s: %v", data, err)
	}
}

// TC-132: the server lists two tools, each with an input and an output
// schema (AC9.1.1).
func TestListsTwoToolsWithSchemas(t *testing.T) {
	cs := connect(t, &fakeBackend{}, Options{Version: "1.2.3"}, nil)
	if got := cs.InitializeResult().ServerInfo; got.Name != "llmtap" || got.Version != "1.2.3" {
		t.Errorf("server info %+v", got)
	}
	list, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	tools := map[string]*mcp.Tool{}
	for _, tool := range list.Tools {
		tools[tool.Name] = tool
	}
	if len(tools) != 2 || tools[ToolReplay] == nil || tools[ToolCases] == nil {
		t.Fatalf("tools %v, want %s and %s", tools, ToolReplay, ToolCases)
	}
	props := func(schema any) map[string]any {
		m, _ := schema.(map[string]any)
		if m["type"] != "object" {
			t.Errorf("schema %v is not an object schema", schema)
		}
		p, _ := m["properties"].(map[string]any)
		return p
	}
	for name, want := range map[string][]string{
		ToolReplay: {"prompt", "prompt_patch", "model", "prompt_id", "filter", "limit"},
		ToolCases:  {"model", "prompt_id", "text", "limit"},
	} {
		in := props(tools[name].InputSchema)
		for _, field := range want {
			p, _ := in[field].(map[string]any)
			if p == nil || p["description"] == "" || p["description"] == nil {
				t.Errorf("%s: input field %s is missing or undescribed: %v", name, field, in[field])
			}
		}
		if required, _ := tools[name].InputSchema.(map[string]any)["required"].([]any); len(required) != 0 {
			t.Errorf("%s: required %v, want every argument optional in the schema", name, required)
		}
		if tools[name].Description == "" || tools[name].OutputSchema == nil {
			t.Errorf("%s: no description or no output schema", name)
		}
	}
	if out := props(tools[ToolReplay].OutputSchema); out["run_id"] == nil || out["regressed"] == nil || out["cost"] == nil || out["counts"] == nil {
		t.Errorf("replay output schema %v", out)
	}
	if a := tools[ToolCases].Annotations; a == nil || !a.ReadOnlyHint {
		t.Errorf("%s is not marked read-only: %+v", ToolCases, a)
	}
	if a := tools[ToolReplay].Annotations; a == nil || a.ReadOnlyHint {
		t.Errorf("%s is marked read-only; it spends money: %+v", ToolReplay, a)
	}
}

// TC-134: bad arguments come back as error results the agent can act on,
// and the server goes on answering (AC9.1.3).
func TestBadArgumentsAreErrorResults(t *testing.T) {
	b := &fakeBackend{}
	cs := connect(t, b, Options{}, nil)
	for _, tc := range []struct {
		tool string
		args map[string]any
		want string
	}{
		{ToolReplay, map[string]any{}, "prompt or prompt_patch"},
		{ToolReplay, map[string]any{"model": "claude-x"}, "prompt or prompt_patch"},
		{ToolReplay, map[string]any{"prompt": "p", "prompt_patch": []any{map[string]any{"find": "a", "replace": "b"}}}, "not both"},
		{ToolReplay, map[string]any{"prompt": "p", "limit": -1}, "limit"},
		{ToolReplay, map[string]any{"prompt_patch": []any{map[string]any{"find": "", "replace": "b"}}}, "find"},
		{ToolCases, map[string]any{"limit": -1}, "limit"},
		{ToolCases, map[string]any{"limit": "many"}, "limit"},
		{ToolReplay, map[string]any{"prompt": "p", "sample": 3}, "sample"},
	} {
		res := call(t, cs, tc.tool, tc.args)
		if !res.IsError || !strings.Contains(text(res), tc.want) {
			t.Errorf("%s %v: isError %v, text %q, want an error naming %q", tc.tool, tc.args, res.IsError, text(res), tc.want)
		}
	}
	if len(b.replays)+len(b.lists) != 0 {
		t.Errorf("the backend was called with bad arguments: %v %v", b.replays, b.lists)
	}
	if res := call(t, cs, ToolCases, map[string]any{}); res.IsError {
		t.Errorf("after the errors, a good call failed: %s", text(res))
	}
}

// AC9.1.3: a failure in the backend is an error result with its text, and
// a panic in a tool does not take the server down.
func TestBackendFailuresAreErrorResults(t *testing.T) {
	b := &fakeBackend{
		replay: func(context.Context, ReplayInput, func(int, int)) (ReplayOutput, error) {
			return ReplayOutput{}, errors.New("ANTHROPIC_API_KEY is not set")
		},
		cases: func(context.Context, CasesInput) (CasesOutput, error) { panic("boom") },
	}
	cs := connect(t, b, Options{}, nil)
	res := call(t, cs, ToolReplay, map[string]any{"prompt": "p"})
	if !res.IsError || !strings.Contains(text(res), "ANTHROPIC_API_KEY is not set") {
		t.Errorf("isError %v, text %q", res.IsError, text(res))
	}
	res = call(t, cs, ToolCases, map[string]any{})
	if !res.IsError || !strings.Contains(text(res), "internal error") {
		t.Errorf("a panic: isError %v, text %q", res.IsError, text(res))
	}
	b.cases = nil
	if res := call(t, cs, ToolCases, map[string]any{}); res.IsError {
		t.Errorf("after a panic, a good call failed: %s", text(res))
	}
}

// AC9.2.1 at the contract: arguments reach the backend as given, the
// default limit is 25, and the result is returned both as structured
// content and as text an agent can read.
func TestReplayPassesArgumentsAndReturnsTheResult(t *testing.T) {
	score := 0.15
	b := &fakeBackend{replay: func(context.Context, ReplayInput, func(int, int)) (ReplayOutput, error) {
		return ReplayOutput{
			RunID: "20261220-abc", Status: "complete", Verdict: VerdictRegressed, Summary: "1 of 4 judged cases regressed",
			Counts:    Counts{Cases: 4, Replayed: 4, Equivalent: 3, Regressed: 1},
			Regressed: []Regression{{CaseID: 2, Model: "claude-b", Score: &score, Reason: "Does not say where the parcel is."}},
			Cost:      Cost{ReplayUSD: 0.01, JudgeUSD: 0.002, TotalUSD: 0.012},
		}, nil
	}}
	cs := connect(t, b, Options{}, nil)
	res := call(t, cs, ToolReplay, map[string]any{"prompt": "Be brief.", "model": "claude-x", "prompt_id": "abc123",
		"filter": map[string]any{"tag": "smoke", "text": "parcel"}})
	in := b.lastReplay(t)
	if in.Prompt != "Be brief." || in.Model != "claude-x" || in.PromptID != "abc123" || in.Filter == nil || in.Filter.Tag != "smoke" || in.Filter.Text != "parcel" {
		t.Errorf("backend got %+v", in)
	}
	if in.Limit != DefaultReplayLimit || DefaultReplayLimit != 25 {
		t.Errorf("limit %d, want the default of 25", in.Limit)
	}
	var out ReplayOutput
	structured(t, res, &out)
	if out.RunID != "20261220-abc" || out.Counts.Regressed != 1 || len(out.Regressed) != 1 || out.Regressed[0].Reason == "" || out.Cost.TotalUSD != 0.012 {
		t.Errorf("structured result %+v", out)
	}
	for _, want := range []string{"20261220-abc", "1 of 4 judged cases regressed", "case 2", "Does not say where the parcel is.", "0.15"} {
		if !strings.Contains(text(res), want) {
			t.Errorf("the text of the result lacks %q:\n%s", want, text(res))
		}
	}

	call(t, cs, ToolReplay, map[string]any{"prompt_patch": []any{map[string]any{"find": "careful", "replace": "quick"}}, "limit": 3})
	if in := b.lastReplay(t); in.Limit != 3 || len(in.PromptPatch) != 1 || in.PromptPatch[0] != (Patch{Find: "careful", Replace: "quick"}) {
		t.Errorf("backend got %+v", in)
	}
}

// TC-136 at the contract: a limit above the server's cap is lowered to it
// and the result says so (AC9.2.2).
func TestReplayLimitIsCapped(t *testing.T) {
	b := &fakeBackend{}
	cs := connect(t, b, Options{MaxCases: 50}, nil)
	res := call(t, cs, ToolReplay, map[string]any{"prompt": "p", "limit": 10000})
	if in := b.lastReplay(t); in.Limit != 50 {
		t.Errorf("limit %d reached the backend, want 50", in.Limit)
	}
	var out ReplayOutput
	structured(t, res, &out)
	if len(out.Notes) != 1 || !strings.Contains(out.Notes[0], "50") || !strings.Contains(out.Notes[0], "mcp.max_cases") || !strings.Contains(text(res), "mcp.max_cases") {
		t.Errorf("notes %v, text %q: the cap is not stated", out.Notes, text(res))
	}
	// 0 means the default, which a low cap lowers too, silently.
	cs = connect(t, b, Options{MaxCases: 5}, nil)
	res = call(t, cs, ToolReplay, map[string]any{"prompt": "p"})
	structured(t, res, &out)
	if in := b.lastReplay(t); in.Limit != 5 {
		t.Errorf("default limit %d under a cap of 5", in.Limit)
	}
}

// TC-137 at the contract: progress notifications arrive during a run, and
// cancelling the call cancels the work (AC9.2.3).
func TestReplayReportsProgressAndIsCancelled(t *testing.T) {
	type note struct {
		progress, total float64
		message         string
	}
	notes := make(chan note, 16)
	stopped := make(chan struct{})
	b := &fakeBackend{replay: func(ctx context.Context, _ ReplayInput, progress func(int, int)) (ReplayOutput, error) {
		progress(1, 4)
		progress(2, 4)
		<-ctx.Done()
		close(stopped)
		return ReplayOutput{}, ctx.Err()
	}}
	cs := connect(t, b, Options{}, &mcp.ClientOptions{
		ProgressNotificationHandler: func(_ context.Context, req *mcp.ProgressNotificationClientRequest) {
			notes <- note{req.Params.Progress, req.Params.Total, req.Params.Message}
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		params := &mcp.CallToolParams{Name: ToolReplay, Arguments: map[string]any{"prompt": "p"}}
		params.SetProgressToken("tok-1")
		_, err := cs.CallTool(ctx, params)
		done <- err
	}()
	for i, want := range []note{{1, 4, "replayed and judged 1 of 4 cases"}, {2, 4, "replayed and judged 2 of 4 cases"}} {
		select {
		case got := <-notes:
			if got != want {
				t.Errorf("progress %d: %+v, want %+v", i, got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no progress notification")
		}
	}
	cancel()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("cancelling the call did not cancel the backend")
	}
	if err := <-done; err == nil {
		t.Error("the cancelled call returned no error")
	}
}

// Without a progress token the client did not ask for progress, and none
// is sent.
func TestNoProgressWithoutAToken(t *testing.T) {
	got := make(chan struct{}, 4)
	b := &fakeBackend{replay: func(_ context.Context, _ ReplayInput, progress func(int, int)) (ReplayOutput, error) {
		progress(1, 2)
		return ReplayOutput{RunID: "r"}, nil
	}}
	cs := connect(t, b, Options{}, &mcp.ClientOptions{
		ProgressNotificationHandler: func(context.Context, *mcp.ProgressNotificationClientRequest) { got <- struct{}{} },
	})
	call(t, cs, ToolReplay, map[string]any{"prompt": "p"})
	call(t, cs, ToolCases, map[string]any{}) // a round trip after which a notification would have arrived
	select {
	case <-got:
		t.Error("a progress notification was sent without a token")
	default:
	}
}

// AC9.3.1 at the contract: the cases tool passes its filter on, defaults
// and caps its limit, and says when the cap applied.
func TestCasesArgumentsAndLimit(t *testing.T) {
	b := &fakeBackend{cases: func(_ context.Context, in CasesInput) (CasesOutput, error) {
		return CasesOutput{Total: 3, Cases: []Case{{ID: 7, Model: "claude-a", Output: "Hi."}}}, nil
	}}
	cs := connect(t, b, Options{}, nil)
	res := call(t, cs, ToolCases, map[string]any{"model": "claude-a", "prompt_id": "abc", "text": "parcel"})
	if in := b.lastList(t); in != (CasesInput{Model: "claude-a", PromptID: "abc", Text: "parcel", Limit: DefaultCasesLimit}) {
		t.Errorf("backend got %+v", in)
	}
	var out CasesOutput
	structured(t, res, &out)
	if out.Total != 3 || len(out.Cases) != 1 || out.Cases[0].ID != 7 {
		t.Errorf("result %+v", out)
	}
	if !strings.Contains(text(res), `"id":7`) && !strings.Contains(text(res), `"id": 7`) {
		t.Errorf("the text of the result does not carry the cases: %s", text(res))
	}
	res = call(t, cs, ToolCases, map[string]any{"limit": 500})
	structured(t, res, &out)
	if in := b.lastList(t); in.Limit != MaxCasesLimit || MaxCasesLimit != 50 {
		t.Errorf("limit %d, want 50", in.Limit)
	}
	if len(out.Notes) == 0 || !strings.Contains(out.Notes[0], "50") {
		t.Errorf("notes %v: the limit of 50 is not stated", out.Notes)
	}
}

// TC-133 at the contract: over a byte stream, everything the server writes
// is a JSON-RPC message, whatever is logged (AC9.1.2).
func TestServeWritesOnlyProtocolFrames(t *testing.T) {
	inR, inW := io.Pipe()
	var out lockedBuffer
	var logs lockedBuffer
	log := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	b := &fakeBackend{cases: func(context.Context, CasesInput) (CasesOutput, error) {
		return CasesOutput{}, errors.New("the store is gone")
	}}
	done := make(chan error, 1)
	go func() { done <- Serve(context.Background(), b, Options{Version: "1", Log: log}, inR, &out) }()

	for _, frame := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`, //nolint:misspell // the protocol's spelling
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`, //nolint:misspell // the protocol's spelling
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"cases","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"replay_regression","arguments":{"prompt":"p"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"nope","arguments":{}}}`,
	} {
		if _, err := io.WriteString(inW, frame+"\n"); err != nil {
			t.Fatal(err)
		}
	}
	// Wait for every answer, then close stdin: that is how a client ends
	// a stdio session, and the server must return cleanly.
	deadline := time.Now().Add(5 * time.Second)
	answered := func() bool {
		for _, id := range []string{`"id":1`, `"id":2`, `"id":3`, `"id":4`, `"id":5`} {
			if !strings.Contains(out.String(), id) {
				return false
			}
		}
		return true
	}
	for !answered() { // answers may come in any order
		if time.Now().After(deadline) {
			t.Fatalf("not every request was answered; stdout:\n%s", out.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
	_ = inW.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Serve returned %v when stdin closed, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return when stdin closed")
	}

	ids := map[float64]map[string]any{}
	sc := bufio.NewScanner(strings.NewReader(out.String()))
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		var msg map[string]any
		if err := json.Unmarshal(sc.Bytes(), &msg); err != nil || msg["jsonrpc"] != "2.0" {
			t.Errorf("stdout line is not a JSON-RPC message: %q", sc.Text())
			continue
		}
		if id, ok := msg["id"].(float64); ok {
			ids[id] = msg
		}
	}
	for id := 1.0; id <= 5; id++ {
		if ids[id] == nil {
			t.Errorf("no response to request %v", id)
		}
	}
	if res, _ := ids[3]["result"].(map[string]any); res["isError"] != true {
		t.Errorf("request 3: %v, want an isError result", ids[3])
	}
	if ids[5]["error"] == nil {
		t.Errorf("an unknown tool: %v, want a protocol error", ids[5])
	}
	if !strings.Contains(logs.String(), "the store is gone") {
		t.Errorf("the tool failure was not logged:\n%s", logs.String())
	}
}

// Cancelling the context ends Serve even while stdin stays open.
func TestServeStopsWhenCancelled(t *testing.T) {
	inR, inW := io.Pipe()
	defer func() { _ = inW.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, &fakeBackend{}, Options{}, inR, &lockedBuffer{}) }()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Serve returned %v on cancel, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return when cancelled")
	}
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
