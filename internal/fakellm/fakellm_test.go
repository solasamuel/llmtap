package fakellm

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

func post(t *testing.T, url, body string, hdr map[string]string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func readAll(t *testing.T, r io.Reader) string {
	t.Helper()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestDefaultAnthropicMessage(t *testing.T) {
	s := New(t)
	resp := post(t, s.URL+"/v1/messages", `{"model":"m","messages":[]}`, nil)
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("status %d, type %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	var msg struct {
		Type    string
		Content []struct{ Type, Text string }
		Usage   struct{ InputTokens, OutputTokens int } `json:"usage"`
	}
	if err := json.Unmarshal([]byte(readAll(t, resp.Body)), &msg); err != nil {
		t.Fatal(err)
	}
	if msg.Type != "message" || len(msg.Content) != 1 || msg.Content[0].Text == "" {
		t.Fatalf("msg = %+v", msg)
	}
}

func TestDefaultStreamsWhenRequested(t *testing.T) {
	s := New(t)
	for path, terminal := range map[string]string{"/v1/messages": "event: message_stop", "/v1/chat/completions": "data: [DONE]"} {
		resp := post(t, s.URL+path, `{"stream":true}`, nil)
		if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
			t.Fatalf("%s: content type %q", path, ct)
		}
		if body := readAll(t, resp.Body); !strings.Contains(body, terminal) {
			t.Fatalf("%s: stream lacks %q:\n%s", path, terminal, body)
		}
	}
}

func TestDefaultOpenAIChatAndModels(t *testing.T) {
	s := New(t)
	if body := readAll(t, post(t, s.URL+"/v1/chat/completions", `{}`, nil).Body); !strings.Contains(body, `"chat.completion"`) {
		t.Fatalf("body = %s", body)
	}
	resp, err := http.Get(s.URL + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != 200 {
		t.Fatalf("models status %d", resp.StatusCode)
	}
	resp2, err := http.Get(s.URL + "/nope")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp2.Body.Close() }()
	if resp2.StatusCode != 404 {
		t.Fatalf("unknown path status %d", resp2.StatusCode)
	}
}

func TestScriptedResponseAndRequestLog(t *testing.T) {
	s := New(t)
	s.On("POST", "/v1/messages", Response{Status: 429, Header: http.Header{"Retry-After": {"1"}}, Body: []byte(`{"type":"error"}`)})
	resp := post(t, s.URL+"/v1/messages?beta=1", `{"x":1}`, map[string]string{"x-api-key": "sk-test"})
	if resp.StatusCode != 429 || resp.Header.Get("Retry-After") != "1" || readAll(t, resp.Body) != `{"type":"error"}` {
		t.Fatalf("status %d", resp.StatusCode)
	}
	reqs := s.Requests()
	if len(reqs) != 1 {
		t.Fatalf("%d requests logged", len(reqs))
	}
	r := reqs[0]
	if r.Method != "POST" || r.Path != "/v1/messages" || r.RawQuery != "beta=1" || string(r.Body) != `{"x":1}` || r.Header.Get("x-api-key") != "sk-test" {
		t.Fatalf("request = %+v", r)
	}
}

func TestScriptedResponsesAreServedInOrderAndTheLastRepeats(t *testing.T) {
	s := New(t)
	s.On("POST", "/v1/messages", Response{Status: 500}, Response{Status: 200, Body: []byte("ok")})
	var got []int
	for range 3 {
		got = append(got, post(t, s.URL+"/v1/messages", `{}`, nil).StatusCode)
	}
	if got[0] != 500 || got[1] != 200 || got[2] != 200 {
		t.Fatalf("statuses = %v", got)
	}
}

func TestChunksAreFlushedWithTheirDelays(t *testing.T) {
	s := New(t)
	s.On("POST", "/v1/messages", Response{
		Header: http.Header{"Content-Type": {"text/event-stream"}},
		Chunks: []Chunk{{Data: "data: one\n\n"}, {Data: "data: two\n\n", Delay: 200 * time.Millisecond}},
	})
	start := time.Now()
	resp := post(t, s.URL+"/v1/messages", `{}`, nil)
	br := bufio.NewReader(resp.Body)
	if _, err := br.ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	if first := time.Since(start); first > 150*time.Millisecond {
		t.Fatalf("first chunk arrived after %v; it was not flushed on its own", first)
	}
	readAll(t, br)
	if total := time.Since(start); total < 200*time.Millisecond {
		t.Fatalf("stream finished in %v; the second chunk's delay was ignored", total)
	}
}

func TestGzipAndTruncate(t *testing.T) {
	s := New(t)
	s.On("GET", "/gz", Response{Body: []byte(`{"hello":"world"}`), Gzip: true})
	req, _ := http.NewRequest("GET", s.URL+"/gz", nil)
	req.Header.Set("Accept-Encoding", "gzip") // set explicitly so the client does not decode for us
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.Header.Get("Content-Encoding") != "gzip" {
		t.Fatal("no gzip content encoding")
	}
	zr, err := gzip.NewReader(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if got := readAll(t, zr); got != `{"hello":"world"}` {
		t.Fatalf("decoded = %q", got)
	}

	s.On("POST", "/cut", Response{Chunks: []Chunk{{Data: "data: partial\n\n"}}, Truncate: true})
	cut := post(t, s.URL+"/cut", `{}`, nil)
	if _, err := io.ReadAll(cut.Body); err == nil {
		t.Fatal("a truncated response must fail the client's read")
	}
}

func TestTracksInFlightAndFirstByteTime(t *testing.T) {
	s := New(t)
	s.On("POST", "/v1/messages", Response{Delay: 100 * time.Millisecond, Body: []byte("{}")})
	var wg sync.WaitGroup
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := http.Post(s.URL+"/v1/messages", "application/json", strings.NewReader("{}"))
			if err == nil {
				_ = resp.Body.Close()
			}
		}()
	}
	wg.Wait()
	if s.MaxInFlight() < 2 {
		t.Fatalf("max in flight = %d, want concurrent requests to be observed", s.MaxInFlight())
	}
	for _, r := range s.Requests() {
		if r.FirstByteAt.IsZero() || r.FirstByteAt.After(r.DoneAt) {
			t.Fatalf("timestamps = %v / %v", r.FirstByteAt, r.DoneAt)
		}
	}
}
