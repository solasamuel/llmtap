package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/solasamuel/llmtap/internal/exit"
	"github.com/solasamuel/llmtap/internal/mcpserver"
)

// mcpRig is `llmtap mcp` running in process over pipes, with an MCP client
// connected to it.
type mcpRig struct {
	*replayRig
	cs             *mcp.ClientSession
	stdout, stderr *syncBuffer
	exited         chan int
}

// startMCP runs `llmtap mcp` against the rig's store and fake provider.
func startMCP(t *testing.T, r *replayRig, co *mcp.ClientOptions, args ...string) *mcpRig {
	t.Helper()
	m := &mcpRig{replayRig: r, stdout: &syncBuffer{}, stderr: &syncBuffer{}, exited: make(chan int, 1)}
	inR, inW := io.Pipe()   // client to server
	outR, outW := io.Pipe() // server to client
	ctx, cancel := context.WithCancel(context.Background())
	args = append([]string{"mcp", "--store", r.store, "--state-dir", r.state, "--replay-upstream", r.up.URL}, args...)
	go func() {
		// The record of stdout is written before the client is handed the
		// bytes, so a test that has an answer can read it in the record.
		m.exited <- RunIO(ctx, args, inR, io.MultiWriter(m.stdout, outW), m.stderr, envOf(r.env))
		_ = outW.Close()
	}()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, co).
		Connect(ctx, &mcp.IOTransport{Reader: outR, Writer: inW}, nil)
	if err != nil {
		cancel()
		t.Fatalf("connect: %v\nstderr:\n%s", err, m.stderr.String())
	}
	m.cs = cs
	t.Cleanup(func() {
		_ = cs.Close()
		_ = inW.Close()
		select {
		case <-m.exited:
		case <-time.After(10 * time.Second):
			t.Error("llmtap mcp did not exit when its input closed")
		}
		cancel()
		for _, key := range []string{replayAnthropicKey, replayOpenAIKey} {
			if strings.Contains(m.stdout.String()+m.stderr.String(), key) {
				t.Error("an API key was written to stdout or stderr")
			}
		}
	})
	return m
}

func (m *mcpRig) call(tool string, args map[string]any) *mcp.CallToolResult {
	m.t.Helper()
	res, err := m.cs.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		m.t.Fatalf("%s: protocol error, want a tool result: %v", tool, err)
	}
	return res
}

func resultText(res *mcp.CallToolResult) string {
	var parts []string
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			parts = append(parts, tc.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func decodeResult(t *testing.T, res *mcp.CallToolResult, v any) {
	t.Helper()
	if res.IsError {
		t.Fatalf("an error result: %s", resultText(res))
	}
	data, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, v); err != nil {
		t.Fatalf("structured content %s: %v", data, err)
	}
}

// TC-132 and TC-133 in process: `llmtap mcp` completes the handshake and
// lists its tools over stdio, and at debug level everything on stdout is
// still a protocol frame while the logs go to stderr (AC9.1.1, AC9.1.2).
func TestMCPServesOverStdio(t *testing.T) {
	m := startMCP(t, newReplayRig(t), nil, "--log-level", "debug")
	if info := m.cs.InitializeResult().ServerInfo; info.Name != "llmtap" || info.Version != Version {
		t.Errorf("server info %+v", info)
	}
	list, err := m.cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range list.Tools {
		names = append(names, tool.Name)
	}
	if strings.Join(names, ",") != "cases,replay_regression" {
		t.Errorf("tools %v", names)
	}
	if res := m.call(mcpserver.ToolCases, map[string]any{"limit": -1}); !res.IsError {
		t.Errorf("limit -1 was accepted: %s", resultText(res))
	}
	m.call(mcpserver.ToolCases, map[string]any{})

	sc := bufio.NewScanner(strings.NewReader(m.stdout.String()))
	sc.Buffer(nil, 4<<20)
	lines := 0
	for sc.Scan() {
		lines++
		var msg map[string]any
		if err := json.Unmarshal(sc.Bytes(), &msg); err != nil || msg["jsonrpc"] != "2.0" {
			t.Errorf("stdout line is not a JSON-RPC message: %q", sc.Text())
		}
	}
	if lines < 4 {
		t.Errorf("%d lines on stdout, want at least the four answers", lines)
	}
	if !strings.Contains(m.stderr.String(), "level=DEBUG") || !strings.Contains(m.stderr.String(), "mcp server started") {
		t.Errorf("no debug logs on stderr:\n%s", m.stderr.String())
	}
}

// A server that cannot work says so and exits before serving: an MCP
// client shows its stderr, and a session that fails on every call would
// hide the reason.
func TestMCPRefusesToStartWithoutAStore(t *testing.T) {
	r := newReplayRig(t)
	for name, args := range map[string][]string{
		"no store":      {"mcp", "--state-dir", r.state},
		"missing store": {"mcp", "--store", r.store + ".absent", "--state-dir", r.state},
		"bad cap":       {"mcp", "--store", r.store, "--max-cases", "0"},
		"stray arg":     {"mcp", "--store", r.store, "serve"},
	} {
		var out, errb syncBuffer
		code := RunIO(context.Background(), args, strings.NewReader(""), &out, &errb, envOf(r.env))
		if code != exit.Usage || out.String() != "" || errb.String() == "" {
			t.Errorf("%s: exit %d, stdout %q, stderr %q; want exit 2 and nothing on stdout", name, code, out.String(), errb.String())
		}
	}
}

// Closing stdin is how a client ends the session: exit 0.
func TestMCPExitsCleanlyWhenInputCloses(t *testing.T) {
	r := newReplayRig(t)
	var out, errb syncBuffer
	code := RunIO(context.Background(), []string{"mcp", "--store", r.store, "--state-dir", r.state}, strings.NewReader(""), &out, &errb, envOf(r.env))
	if code != exit.OK || out.String() != "" {
		t.Errorf("exit %d, stdout %q, stderr %q", code, out.String(), errb.String())
	}
}
