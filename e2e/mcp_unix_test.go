//go:build !windows

package e2e

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/solasamuel/llmtap/internal/fakellm"
)

// mcpProc is the built binary running `llmtap mcp`, with a client session
// on its standard input and output.
type mcpProc struct {
	cmd            *exec.Cmd
	cs             *mcp.ClientSession
	stdin          io.WriteCloser
	stdout, stderr *lockedBuffer
}

func startMCP(t *testing.T, dir string, env []string, args ...string) *mcpProc {
	t.Helper()
	p := &mcpProc{stdout: &lockedBuffer{}, stderr: &lockedBuffer{}}
	p.cmd = exec.Command(bin, append([]string{"mcp", "--store", "cases.db"}, args...)...)
	p.cmd.Dir, p.cmd.Env, p.cmd.Stderr = dir, env, p.stderr
	stdin, err := p.cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := p.cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.cmd.Process.Kill() })
	p.stdin = stdin
	// The client reads the server's stdout through a tee, so the test can
	// check every byte the server wrote.
	p.cs, err = mcp.NewClient(&mcp.Implementation{Name: "e2e", Version: "1"}, nil).
		Connect(context.Background(), &mcp.IOTransport{Reader: io.NopCloser(io.TeeReader(stdout, p.stdout)), Writer: stdin}, nil)
	if err != nil {
		t.Fatalf("connect: %v\n%s", err, p.stderr.String())
	}
	return p
}

func (p *mcpProc) wait(t *testing.T) int {
	t.Helper()
	done := make(chan struct{})
	go func() { _ = p.cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatalf("llmtap mcp did not exit\n%s", p.stderr.String())
	}
	return p.cmd.ProcessState.ExitCode()
}

func (p *mcpProc) call(t *testing.T, tool string, args map[string]any) (map[string]any, string, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res, err := p.cs.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v\n%s", tool, err, p.stderr.String())
	}
	var text []string
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			text = append(text, tc.Text)
		}
	}
	out, _ := res.StructuredContent.(map[string]any)
	return out, strings.Join(text, "\n"), res.IsError
}

// TC-132, TC-133 and TC-135 end to end: the built binary speaks MCP over
// its real standard streams. A client lists the tools, checks a prompt
// edit that makes one case regress, and looks at a case. At debug level
// every line on standard output is still a JSON-RPC message, and closing
// the input ends the server with exit 0.
func TestMCPSessionAgainstTheBinary(t *testing.T) {
	dir := recordedStore(t, 6)
	up := fakellm.New(t)
	judgeAware(up, "question 4")
	p := startMCP(t, dir, []string{"ANTHROPIC_API_KEY=" + e2eKey}, "--replay-upstream", up.URL, "--log-level", "debug")

	list, err := p.cs.ListTools(context.Background(), nil)
	if err != nil || len(list.Tools) != 2 {
		t.Fatalf("tools %v, %v", list, err)
	}
	out, text, isErr := p.call(t, "replay_regression", map[string]any{
		"prompt_patch": []any{map[string]any{"find": "brief", "replace": "short"}}, "model": "claude-opus-5-5",
	})
	if isErr {
		t.Fatalf("replay_regression: %s", text)
	}
	counts, _ := out["counts"].(map[string]any)
	regressed, _ := out["regressed"].([]any)
	if out["verdict"] != "regressed" || counts["cases"] != json.Number("6") && counts["cases"] != 6.0 || len(regressed) != 1 {
		t.Fatalf("result %v", out)
	}
	if first, _ := regressed[0].(map[string]any); first["reason"] != "Leaves out the delivery date." {
		t.Errorf("regressed %v", regressed)
	}
	runID, _ := out["run_id"].(string)
	if run, results := stored(t, dir); run.ID != runID || len(results) != 6 {
		t.Errorf("run %s with %d results; the tool named %q", run.ID, len(results), runID)
	}
	// The same run, read back by the command a person would use.
	if res := runIn(t, dir, "report", runID, "--store", "cases.db"); res.code != 1 || !strings.Contains(res.stdout, "Leaves out the delivery date.") {
		t.Errorf("llmtap report %s: exit %d\n%s\n%s", runID, res.code, res.stdout, res.stderr)
	}

	sent := len(up.Requests())
	out, text, isErr = p.call(t, "cases", map[string]any{"text": "question 2"})
	if cases, _ := out["cases"].([]any); isErr || len(cases) != 1 || len(up.Requests()) != sent {
		t.Errorf("cases: error %v, %v\n%s", isErr, out, text)
	}
	if _, text, isErr = p.call(t, "replay_regression", map[string]any{}); !isErr || !strings.Contains(text, "prompt") {
		t.Errorf("no arguments: error %v, %q", isErr, text)
	}

	_ = p.cs.Close()
	_ = p.stdin.Close()
	if code := p.wait(t); code != 0 {
		t.Errorf("exit %d when the input closed, want 0\n%s", code, p.stderr.String())
	}
	sc := bufio.NewScanner(strings.NewReader(p.stdout.String()))
	sc.Buffer(nil, 4<<20)
	lines := 0
	for sc.Scan() {
		lines++
		var msg map[string]any
		if err := json.Unmarshal(sc.Bytes(), &msg); err != nil || msg["jsonrpc"] != "2.0" {
			t.Errorf("stdout line is not a JSON-RPC message: %q", sc.Text())
		}
	}
	if lines < 5 {
		t.Errorf("%d lines on stdout", lines)
	}
	logs := p.stderr.String()
	if !strings.Contains(logs, "level=DEBUG") || !strings.Contains(logs, "replay started") {
		t.Errorf("stderr has no debug logs of the run:\n%s", logs)
	}
	if strings.Contains(logs+p.stdout.String(), e2eKey) {
		t.Error("the API key was written out")
	}
}

// A signal ends an idle server at once, with exit 0, though its input is
// still open.
func TestMCPStopsOnSigterm(t *testing.T) {
	dir := recordedStore(t, 1)
	p := startMCP(t, dir, nil)
	start := time.Now()
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if code := p.wait(t); code != 0 || time.Since(start) > 5*time.Second {
		t.Errorf("exit %d after %s\n%s", code, time.Since(start), p.stderr.String())
	}
}

// A store that is not there stops the server before it serves, with the
// reason on standard error and nothing on standard output.
func TestMCPWithoutAStoreExits2(t *testing.T) {
	res := runIn(t, t.TempDir(), "mcp", "--store", "absent.db")
	if res.code != 2 || res.stdout != "" || !strings.Contains(res.stderr, "absent.db") {
		t.Errorf("exit %d, stdout %q, stderr %q", res.code, res.stdout, res.stderr)
	}
}
