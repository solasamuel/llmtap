package logging

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestNewRespectsLevel(t *testing.T) {
	var b bytes.Buffer
	log, err := New(&b, "warn", "text")
	if err != nil {
		t.Fatal(err)
	}
	log.Info("quiet")
	log.Warn("loud")
	if out := b.String(); strings.Contains(out, "quiet") || !strings.Contains(out, "loud") {
		t.Fatalf("output = %q", out)
	}
}

func TestNewJSONFormat(t *testing.T) {
	var b bytes.Buffer
	log, err := New(&b, "debug", "json")
	if err != nil {
		t.Fatal(err)
	}
	log.Debug("hello", "n", 1)
	var line map[string]any
	if err := json.Unmarshal(b.Bytes(), &line); err != nil {
		t.Fatalf("not JSON: %q", b.String())
	}
	if line["msg"] != "hello" || line["level"] != "DEBUG" {
		t.Fatalf("line = %v", line)
	}
}

func TestNewRejectsUnknownLevelAndFormat(t *testing.T) {
	if _, err := New(&bytes.Buffer{}, "loud", "text"); err == nil {
		t.Error("unknown level accepted")
	}
	if _, err := New(&bytes.Buffer{}, "info", "xml"); err == nil {
		t.Error("unknown format accepted")
	}
}

// AC1.3.2: a logged exchange carries no body, header value, query string or key.
func TestExchangeNeverLogsSecrets(t *testing.T) {
	const canary = "CANARY-7f3a9"
	req := httptest.NewRequest(http.MethodPost,
		"http://user:"+canary+"@localhost:7070/v1/messages?api_key="+canary,
		strings.NewReader(`{"messages":[{"role":"user","content":"`+canary+`"}]}`))
	req.Header.Set("x-api-key", "sk-ant-"+canary)
	req.Header.Set("Authorization", "Bearer "+canary)
	req.Header.Set("Cookie", "session="+canary)

	ex := FromRequest(req)
	ex.Status = 200
	ex.RequestBytes = 61
	ex.ResponseBytes = 1234
	ex.Duration = 1500 * time.Millisecond
	ex.TTFB = 200 * time.Millisecond

	for _, format := range []string{"text", "json"} {
		var b bytes.Buffer
		log, err := New(&b, "debug", format)
		if err != nil {
			t.Fatal(err)
		}
		log.Debug("exchange", "http", ex)
		log.Info("exchange", slog.Any("http", ex))
		out := b.String()
		if strings.Contains(out, canary) {
			t.Fatalf("%s log leaks the canary:\n%s", format, out)
		}
		for _, want := range []string{"POST", "/v1/messages", "200", "1234"} {
			if !strings.Contains(out, want) {
				t.Errorf("%s log lacks %q:\n%s", format, want, out)
			}
		}
	}
}
