package probe

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/solasamuel/llmtap/internal/model"
)

const (
	propsBody  = `{"model_path":"/home/someone/models/q.gguf","chat_template":"{{ messages }}","build_info":"b13556-07fd344e1","total_slots":2,"default_generation_settings":{"n_ctx":4096}}`
	modelsBody = `{"object":"list","data":[{"id":"qwen3.5-4b","object":"model","owned_by":"llamacpp","meta":{"n_params":4022468096,"size":2813000000}}]}`
	loading    = `{"object":"list","data":[{"id":"qwen3.5-4b","object":"model","meta":null}]}`
)

func sum(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// llamaServer answers /props and /v1/models with the given bodies.
func llamaServer(t *testing.T, props, models func() string) (*url.URL, *atomic.Int64) {
	t.Helper()
	var reads atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/props":
			reads.Add(1)
			_, _ = w.Write([]byte(props()))
		case "/v1/models":
			_, _ = w.Write([]byte(models()))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return u, &reads
}

// TC-242: the identity is the served name, the file's base name, its
// size and parameter count, the build and the hash of the chat template.
// While a model loads, meta is null and size and parameters are unknown.
// The directory of the model file is in nothing that is kept or logged
// (AC14.3.1).
func TestIdentityIsParsedWithoutTheDirectory(t *testing.T) {
	got, err := Parse([]byte(propsBody), []byte(modelsBody))
	if err != nil {
		t.Fatal(err)
	}
	id := got.Identity
	if id.ServedName != "qwen3.5-4b" || id.FileBase != "q.gguf" || id.Build != "b13556-07fd344e1" || id.ChatTemplateSHA256 != sum("{{ messages }}") {
		t.Errorf("identity %+v", id)
	}
	if id.FileSize == nil || *id.FileSize != 2813000000 || id.NParams == nil || *id.NParams != 4022468096 {
		t.Errorf("size %v, parameters %v", id.FileSize, id.NParams)
	}
	if got.TotalSlots != 2 || got.Context != 4096 {
		t.Errorf("slots %d, context %d", got.TotalSlots, got.Context)
	}

	unknown, err := Parse([]byte(propsBody), []byte(loading))
	if err != nil {
		t.Fatal(err)
	}
	if unknown.Identity.FileSize != nil || unknown.Identity.NParams != nil || unknown.Identity.ServedName != "qwen3.5-4b" {
		t.Errorf("meta null: %+v", unknown.Identity)
	}

	windows, err := Parse([]byte(`{"model_path":"C:\\Users\\someone\\models\\q8.gguf","chat_template":"t","build_info":"b1"}`), []byte(modelsBody))
	if err != nil || windows.Identity.FileBase != "q8.gguf" {
		t.Errorf("a Windows path: %+v, %v", windows.Identity, err)
	}

	// Read over HTTP, with every log line kept.
	var logs bytes.Buffer
	u, _ := llamaServer(t, func() string { return propsBody }, func() string { return modelsBody })
	r := &Reader{Log: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))}
	read, err := r.Read(context.Background(), u)
	if err != nil {
		t.Fatal(err)
	}
	if !read.Identity.Equal(id) {
		t.Errorf("read %+v, parsed %+v", read.Identity, id)
	}
	stored, _ := json.Marshal(read.Identity)
	for name, text := range map[string]string{"the identity": string(stored), "its one-line form": read.Identity.String(), "the logs": logs.String()} {
		if strings.Contains(text, "someone") || strings.Contains(text, "/home") {
			t.Errorf("%s holds the directory of the model file: %s", name, text)
		}
	}

	for name, bodies := range map[string][2]string{
		"props is not JSON":   {"<html>", modelsBody},
		"no model is listed":  {propsBody, `{"data":[]}`},
		"models is not JSON":  {propsBody, "nope"},
		"props has no model":  {`{"build_info":"b1"}`, modelsBody},
		"a name with control": {propsBody, `{"data":[{"id":"a\u001b[31mb"}]}`},
	} {
		got, err := Parse([]byte(bodies[0]), []byte(bodies[1]))
		if name == "a name with control" {
			if err != nil || strings.ContainsRune(got.Identity.ServedName, 0x1b) {
				t.Errorf("%s: %q, %v: control characters must be removed", name, got.Identity.ServedName, err)
			}
			continue
		}
		if err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// TC-244: the model file is hashed once; the hash is read from the cache
// while the file's size and modification time stay the same and computed
// again when they change. A file that cannot be read leaves the hash
// empty with one warning and no error (AC14.3.2).
func TestModelFileHashIsCached(t *testing.T) {
	state := t.TempDir()
	path := filepath.Join(t.TempDir(), "model.gguf")
	write := func(content string, at time.Time) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	write("first bytes", at)
	first, err := HashFile(state, path)
	if err != nil || first != sum("first bytes") {
		t.Fatalf("hash %q, %v", first, err)
	}
	// Same size and time, other bytes: only a cache can still say "first".
	write("other bytes", at)
	if again, err := HashFile(state, path); err != nil || again != first {
		t.Errorf("second hash %q, %v: it was not read from the cache", again, err)
	}
	write("other bytes", at.Add(time.Minute)) // touched
	if touched, err := HashFile(state, path); err != nil || touched != sum("other bytes") {
		t.Errorf("after a touch: %q, %v: the file was not hashed again", touched, err)
	}
	cache, _ := os.ReadFile(filepath.Join(state, hashCacheFile))
	if len(cache) == 0 || strings.Contains(string(cache), filepath.Dir(path)) {
		t.Errorf("the cache must exist and must not hold the directory: %s", cache)
	}

	if os.Getuid() == 0 {
		t.Skip("root can read a file with mode 000")
	}
	locked := filepath.Join(t.TempDir(), "locked.gguf")
	if err := os.WriteFile(locked, []byte("x"), 0o000); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	props := strings.Replace(propsBody, "/home/someone/models/q.gguf", locked, 1)
	u, _ := llamaServer(t, func() string { return props }, func() string { return modelsBody })
	r := &Reader{StateDir: state, HashFile: true, Log: slog.New(slog.NewTextHandler(&logs, nil))}
	for range 2 {
		read, err := r.Read(context.Background(), u)
		if err != nil || read.Identity.GGUFSHA256 != "" || read.Identity.FileBase != "locked.gguf" {
			t.Fatalf("unreadable file: %+v, %v", read.Identity, err)
		}
	}
	if n := strings.Count(logs.String(), "level=WARN"); n != 1 {
		t.Errorf("%d warnings, want 1:\n%s", n, logs.String())
	}
	if strings.Contains(logs.String(), filepath.Dir(locked)) {
		t.Errorf("the warning names the directory:\n%s", logs.String())
	}

	// A readable file is hashed into the identity.
	props = strings.Replace(propsBody, "/home/someone/models/q.gguf", path, 1)
	u, _ = llamaServer(t, func() string { return props }, func() string { return modelsBody })
	read, err := r.Read(context.Background(), u)
	if err != nil || read.Identity.GGUFSHA256 != sum("other bytes") {
		t.Errorf("hashed identity %+v, %v", read.Identity, err)
	}
}

// AC14.3.1: the identity is read at start-up and again only when a
// reply's model or build differs from the last one seen. A reading that
// fails leaves the identity unknown and is tried again.
func TestWatcherReadsAgainOnlyOnChange(t *testing.T) {
	reads, fail := 0, false
	current := model.ServedModel{ServedName: "a", FileBase: "a.gguf", Build: "b1"}
	w := NewWatcher(func(context.Context) (model.ServedModel, error) {
		reads++
		if fail {
			return model.ServedModel{}, errors.New("down")
		}
		return current, nil
	})
	ctx := context.Background()
	w.Start(ctx)
	w.Start(ctx) // already known: nothing is read
	for range 3 {
		if got := w.Seen(ctx, "a.gguf", "b1"); got == nil || got.ServedName != "a" {
			t.Fatalf("identity %+v", got)
		}
	}
	if reads != 1 {
		t.Fatalf("%d readings before any change, want 1", reads)
	}
	current = model.ServedModel{ServedName: "b", FileBase: "b.gguf", Build: "b2"}
	if got := w.Seen(ctx, "b.gguf", "b2"); got == nil || got.ServedName != "b" || reads != 2 {
		t.Fatalf("after a change: %+v after %d readings", got, reads)
	}
	if got := w.Seen(ctx, "b.gguf", "b2"); got.ServedName != "b" || reads != 2 {
		t.Fatalf("no change: %d readings", reads)
	}
	fail = true
	if got := w.Seen(ctx, "c.gguf", "b2"); got != nil || reads != 3 {
		t.Fatalf("a failed reading gave %+v after %d readings", got, reads)
	}
	fail = false
	current = model.ServedModel{ServedName: "c", FileBase: "c.gguf", Build: "b2"}
	if got := w.Seen(ctx, "c.gguf", "b2"); got == nil || got.ServedName != "c" || reads != 4 {
		t.Fatalf("after recovery: %+v after %d readings", got, reads)
	}
	if got := w.Current(); got == nil || got.ServedName != "c" {
		t.Errorf("current %+v", got)
	}
}
