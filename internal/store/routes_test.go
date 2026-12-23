package store

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/redact"
)

func onRoute(route string) func(*model.Case) { return func(c *model.Case) { c.Route = route } }

func routeCase(t *testing.T, e *redact.Engine, user, route string) redact.Redacted {
	t.Helper()
	req := []byte(`{"model":"claude-a","max_tokens":8,"messages":[{"role":"user","content":"` + user + `"}]}`)
	resp := []byte(`{"type":"message","role":"assistant","content":[{"type":"text","text":"Hi"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":1}}`)
	return redactRaw(t, e, "anthropic", "/v1/messages", req, resp, onRoute(route))
}

// AC14.1.4: each case records the route it came through; a case stored
// without one is on the default route.
func TestCaseRecordsItsRoute(t *testing.T) {
	g, e := newGolden(t), testEngine(t)
	if _, err := g.SaveCases(ctx, []redact.Redacted{routeCase(t, e, "one", "local"), routeCase(t, e, "two", "")}, SaveOptions{}); err != nil {
		t.Fatal(err)
	}
	cases, err := g.Cases(ctx, Filter{})
	if err != nil || len(cases) != 2 {
		t.Fatalf("%d cases, %v", len(cases), err)
	}
	if cases[0].RouteName() != "local" || cases[1].RouteName() != model.DefaultRoute || cases[1].Route != "" {
		t.Errorf("routes %q, %q; want local, default", cases[0].Route, cases[1].Route)
	}
	one, err := g.Case(ctx, cases[0].ID)
	if err != nil || one.Route != "local" {
		t.Errorf("Case: route %q, %v", one.Route, err)
	}
	for _, bad := range []string{"Local", "a b", "x/y", strings.Repeat("a", 65), "né"} {
		if _, err := g.SaveCases(ctx, []redact.Redacted{routeCase(t, e, "bad "+bad, bad)}, SaveOptions{}); err == nil {
			t.Errorf("route name %q was stored", bad)
		}
	}
}

// Export lines carry the route when it is not the default one, so a store
// that never used routes exports the bytes it always did; import keeps it.
func TestRouteSurvivesExportAndImport(t *testing.T) {
	g, e := newGolden(t), testEngine(t)
	if _, err := g.SaveCases(ctx, []redact.Redacted{routeCase(t, e, "one", "local"), routeCase(t, e, "two", "")}, SaveOptions{}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if n, err := g.Export(ctx, &out); err != nil || n != 2 {
		t.Fatalf("export: %d, %v", n, err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	var withRoute, without int
	for _, line := range lines {
		switch {
		case strings.Contains(line, `"route":"local"`):
			withRoute++
		case !strings.Contains(line, `"route"`):
			without++
		}
	}
	if withRoute != 1 || without != 1 {
		t.Errorf("export lines: %d with the route, %d without; want 1 and 1\n%s", withRoute, without, out.String())
	}

	into := newGolden(t)
	var in []redact.Redacted
	for _, line := range lines {
		var c model.Case
		if err := json.Unmarshal([]byte(line), &c); err != nil {
			t.Fatal(err)
		}
		r, err := e.Apply(c)
		if err != nil {
			t.Fatal(err)
		}
		in = append(in, r)
	}
	if _, err := into.ImportCases(ctx, in); err != nil {
		t.Fatal(err)
	}
	var again bytes.Buffer
	if _, err := into.Export(ctx, &again); err != nil || again.String() != out.String() {
		t.Errorf("export after import differs (%v):\n%s\n%s", err, out.String(), again.String())
	}
}

// A store from before routes is upgraded, and every case in it is on the
// default route.
func TestOlderStoreGainsTheDefaultRoute(t *testing.T) {
	old, err := os.ReadFile("testdata/golden_v1.store")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "cases.db")
	if err := os.WriteFile(path, old, 0o600); err != nil {
		t.Fatal(err)
	}
	g, err := OpenGolden(ctx, path, ReadWrite)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = g.Close() }()
	cases, err := g.Cases(ctx, Filter{})
	if err != nil || len(cases) != 3 {
		t.Fatalf("%d cases, %v", len(cases), err)
	}
	for _, c := range cases {
		if c.RouteName() != model.DefaultRoute {
			t.Errorf("case %d: route %q", c.ID, c.Route)
		}
	}
}
