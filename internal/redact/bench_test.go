package redact

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// conversation builds a request body of at least size bytes that looks like
// real traffic: many turns of prose, some tool calls, a few secrets.
func conversation(size int) []byte {
	type msg struct {
		Role    string `json:"role"`
		Content any    `json:"content"`
	}
	prose := "The quarterly report shows revenue up 12.5% against plan, with task-level detail in section 4. " +
		"Customers asked about refunds, delivery windows and the risk-adjusted forecast for 2027. "
	var msgs []msg
	n := 0
	for i := 0; n < size+size/4; i++ { // tool-call turns are shorter than the estimate
		text := strings.Repeat(prose, 4+i%7)
		switch i % 10 {
		case 3:
			text += fmt.Sprintf(" Contact user%d@example.com for details.", i)
		case 7:
			text += " Card on file: 4111 1111 1111 1111."
		}
		var content any = text
		if i%6 == 5 {
			args, _ := json.Marshal(map[string]any{"query": text[:120], "limit": 10, "filters": []string{"a", "b"}})
			content = []map[string]any{{"type": "tool_use", "id": fmt.Sprintf("toolu_%d", i), "name": "search", "input": json.RawMessage(args)},
				{"type": "text", "text": string(args)}}
		}
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		msgs = append(msgs, msg{role, content})
		n += len(text) + 40
	}
	body, _ := json.Marshal(map[string]any{"model": "claude-test-1", "max_tokens": 1024, "system": strings.Repeat(prose, 20), "messages": msgs})
	return body
}

func BenchmarkJSON1MB(b *testing.B) {
	e := engine(b, func(o *Options) {
		o.Keys = []string{"password", "ssn"}
		o.Patterns = []Pattern{{Name: "order", Regex: `ORD-\d{8}`}}
	})
	body := conversation(1 << 20)
	b.SetBytes(int64(len(body)))
	b.ResetTimer()
	for b.Loop() {
		if _, _, err := e.JSON(body); err != nil {
			b.Fatal(err)
		}
	}
}

// TC-058: redacting a 1 MB body takes under 20 ms (AC4.2.5). The race
// detector slows code several times over, so the budget is only checked
// without it.
func TestRedactionBudget(t *testing.T) {
	if raceEnabled || testing.Short() {
		t.Skip("timing is not meaningful under the race detector or -short")
	}
	e := engine(t)
	body := conversation(1 << 20)
	if len(body) < 1<<20 {
		t.Fatalf("body is %d bytes", len(body))
	}
	out, f, err := e.JSON(body)
	if err != nil || f.Total() == 0 || len(out) == 0 {
		t.Fatalf("findings %v, err %v", f, err)
	}
	best := time.Hour
	for range 5 {
		start := time.Now()
		if _, _, err := e.JSON(body); err != nil {
			t.Fatal(err)
		}
		best = min(best, time.Since(start))
	}
	t.Logf("1 MB body (%d bytes, %d findings): best of 5 = %v", len(body), f.Total(), best)
	if best > 20*time.Millisecond {
		t.Errorf("redacting 1 MB took %v, budget is 20ms", best)
	}
}
