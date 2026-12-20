package cli

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/solasamuel/llmtap/internal/mcpserver"
	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/store"
)

// addCases appends cases to a seeded store.
func addCases(t *testing.T, path string, seeds ...seed) {
	t.Helper()
	g, err := store.OpenGolden(context.Background(), path, store.ReadWrite)
	if err != nil {
		t.Fatal(err)
	}
	e := testEngine(t)
	for _, s := range seeds {
		if _, err := g.SaveCase(context.Background(), s.redacted(t, e), store.SaveOptions{Tags: s.tags}); err != nil {
			t.Fatal(err)
		}
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
}

// TC-139: the cases tool returns the matching cases, newest first, as
// stored (so redacted), with long text cut and the reply within budget
// (AC9.3.1).
func TestMCPCasesFiltersAndTruncates(t *testing.T) {
	r := newReplayRig(t)
	address := "jo.bloggs" + "@" + "example.com"
	addCases(t, r.store,
		seed{"anthropic", "claude-big", sysCareful, strings.Repeat("A very long question. ", 10_000), "Too long to answer.", time.Now().Add(-30 * time.Minute), nil},
		seed{"anthropic", "claude-big", sysCareful, "Write to " + address + " please", "Done.", time.Now().Add(-20 * time.Minute), []string{"mail"}},
	)
	m := startMCP(t, r, nil)

	res := m.call(mcpserver.ToolCases, map[string]any{"model": "claude-big"})
	var out mcpserver.CasesOutput
	decodeResult(t, res, &out)
	if out.Total != 2 || len(out.Cases) != 2 || out.Cases[0].ID != 6 || out.Cases[1].ID != 5 {
		t.Fatalf("total %d, cases %+v; want cases 6 and 5, newest first", out.Total, out.Cases)
	}
	mail, big := out.Cases[0], out.Cases[1]
	if mail.Model != "claude-big" || mail.Provider != "anthropic" || mail.PromptID != model.PromptFingerprint(sysCareful) || mail.System != sysCareful ||
		mail.Output != "Done." || len(mail.Messages) != 1 || mail.Messages[0].Role != "user" || mail.Truncated || len(mail.Tags) != 1 || mail.CapturedAt == "" {
		t.Errorf("case 6: %+v", mail)
	}
	if strings.Contains(resultText(res), address) || !strings.Contains(mail.Messages[0].Text, "Write to ") {
		t.Errorf("the address is in the result, or the text around it is gone: %q", mail.Messages[0].Text)
	}
	if !big.Truncated || !strings.Contains(big.Messages[0].Text, "[cut: ") || !strings.HasPrefix(big.Messages[0].Text, "A very long question.") || big.Output != "Too long to answer." {
		t.Errorf("case 5: truncated %v, text ends %q", big.Truncated, big.Messages[0].Text[max(0, len(big.Messages[0].Text)-60):])
	}
	raw, _ := json.Marshal(res)
	if len(raw) > 2*mcpserver.DefaultBudget.Total {
		t.Errorf("a result of %d bytes for a 200 KB case", len(raw))
	}
	if len(out.Notes) == 0 {
		t.Error("no note says text was cut")
	}

	for name, tc := range map[string]struct {
		args  map[string]any
		total int
		ids   []int64
	}{
		"all, newest first": {map[string]any{}, 6, []int64{6, 5, 4, 3, 2, 1}},
		"limit":             {map[string]any{"limit": 2}, 6, []int64{6, 5}},
		"prompt id":         {map[string]any{"prompt_id": model.PromptFingerprint(sysCareless)}, 1, []int64{3}},
		"no prompt":         {map[string]any{"prompt_id": model.NoPrompt}, 1, []int64{4}},
		"text":              {map[string]any{"text": "PARCEL"}, 1, []int64{1}},
		"model and text":    {map[string]any{"model": "claude-a", "text": "hi"}, 1, []int64{4}},
		"nothing":           {map[string]any{"model": "no-such-model"}, 0, nil},
	} {
		var out mcpserver.CasesOutput
		decodeResult(t, m.call(mcpserver.ToolCases, tc.args), &out)
		var ids []int64
		for _, c := range out.Cases {
			ids = append(ids, c.ID)
		}
		if out.Total != tc.total || len(ids) != len(tc.ids) {
			t.Errorf("%s: total %d, ids %v; want %d, %v", name, out.Total, ids, tc.total, tc.ids)
			continue
		}
		for i := range ids {
			if ids[i] != tc.ids[i] {
				t.Errorf("%s: ids %v, want %v", name, ids, tc.ids)
				break
			}
		}
	}
}

// TC-140: the cases tool reads the store and does nothing else: no
// request leaves, the store's bytes are unchanged, no state is written,
// and no API key is needed (AC9.3.2).
func TestMCPCasesIsReadOnlyAndOffline(t *testing.T) {
	r := newReplayRig(t)
	r.env = map[string]string{}
	before := checksum(t, r.store)
	m := startMCP(t, r, nil)
	for _, args := range []map[string]any{{}, {"text": "parcel"}, {"limit": 50}, {"model": "gpt-a"}} {
		if res := m.call(mcpserver.ToolCases, args); res.IsError {
			t.Fatalf("%v: %s", args, resultText(res))
		}
	}
	if n := len(r.up.Requests()); n != 0 {
		t.Errorf("%d requests were sent", n)
	}
	if checksum(t, r.store) != before {
		t.Error("the store changed")
	}
	for _, path := range []string{r.state, r.store + "-wal", r.store + "-shm"} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s was created (%v)", path, err)
		}
	}
}
