package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/solasamuel/llmtap/internal/exit"
	"github.com/solasamuel/llmtap/internal/store"
)

// richStore is seedStore with what makes a round trip hard: a case seen
// several times, copies stored with deduplication off, and a kept header.
func richStore(t *testing.T) string {
	t.Helper()
	path := seedStore(t)
	g, err := store.OpenGolden(context.Background(), path, store.ReadWrite)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = g.Close() }()
	e := testEngine(t)
	again := seed{provider: "anthropic", model: "claude-a", system: sysCareful, user: "Where is my parcel?", reply: "Elsewhere."}
	for range 2 {
		if _, err := g.SaveCase(context.Background(), again.redacted(t, e), store.SaveOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := g.SaveCase(context.Background(), again.redacted(t, e), store.SaveOptions{NoDedup: true, Tags: []string{"copy"}}); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

func exportOf(t *testing.T, storePath string, env func(string) (string, bool)) string {
	t.Helper()
	code, stdout, stderr := run(t, env, "export", "--store", storePath)
	if code != exit.OK {
		t.Fatalf("export: exit %d\n%s", code, stderr)
	}
	return stdout
}

// stateIn gives each command its own state directory, as two machines would have.
func stateIn(t *testing.T) func(string) (string, bool) {
	return envOf(map[string]string{"LLMTAP_STATE_DIR": filepath.Join(t.TempDir(), "state")})
}

// TC-077: export, import into a new store, export again: the two files are
// byte for byte the same (AC5.4.1, AC5.4.3).
func TestExportImportExportIsByteIdentical(t *testing.T) {
	src := richStore(t)
	before, _ := os.ReadFile(src)
	first := exportOf(t, src, stateIn(t))
	if n := strings.Count(first, "\n"); n != 6 {
		t.Fatalf("exported %d lines, want 6:\n%s", n, first)
	}
	if after, _ := os.ReadFile(src); !bytes.Equal(before, after) {
		t.Error("exporting changed the store")
	}

	dir := t.TempDir()
	fixtures := filepath.Join(dir, "cases.jsonl")
	code, stdout, stderr := run(t, stateIn(t), "export", "--store", src, "-o", fixtures)
	if code != exit.OK || stdout != "" || !strings.Contains(stderr, "6 cases") {
		t.Fatalf("export -o: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	if onDisk, err := os.ReadFile(fixtures); err != nil || string(onDisk) != first {
		t.Fatalf("export -o wrote something else than export to stdout (%v)", err)
	}

	// Imported on "another machine": a different state directory, so a
	// different salt. Already-redacted cases do not depend on it.
	dst := filepath.Join(dir, "imported.db")
	code, stdout, stderr = run(t, stateIn(t), "import", "--store", dst, fixtures)
	if code != exit.OK || stdout != "" {
		t.Fatalf("import: exit %d, stdout %q\n%s", code, stdout, stderr)
	}
	if !strings.Contains(stderr, "6 added") || !strings.Contains(stderr, "0 already") {
		t.Errorf("import summary: %s", stderr)
	}
	second := exportOf(t, dst, stateIn(t))
	if second != first {
		t.Errorf("the second export differs from the first:\n--- first\n%s--- second\n%s", first, second)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 2 {
		t.Errorf("files left beside the stores: %v", entries)
	}
}

// TC-078: importing twice adds nothing the second time, and a secret that
// someone typed into the file is redacted on the way in (AC5.4.2).
func TestImportIsIdempotentAndReRedacts(t *testing.T) {
	src := seedStore(t)
	env := stateIn(t)
	exported := exportOf(t, src, env)
	planted := "sk-" + "ant-api03-" + strings.Repeat("Pl4nted9", 6)
	// A hand edit: the user's question in one line now carries a key, and
	// so does a tag. The line's own request hash is now stale as well.
	edited := strings.Replace(exported, "Cancel order 7", "Cancel order 7 using "+planted, -1)
	edited = strings.Replace(edited, `"tags":["billing","smoke"]`, `"tags":["billing","smoke","`+planted+`"]`, 1)
	if edited == exported || strings.Count(edited, planted) < 3 {
		t.Fatalf("the fixture was not edited as intended:\n%s", exported)
	}
	dir := t.TempDir()
	fixtures := filepath.Join(dir, "cases.jsonl")
	if err := os.WriteFile(fixtures, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}

	dst := filepath.Join(dir, "cases.db")
	code, _, stderr := run(t, env, "import", "--store", dst, fixtures)
	if code != exit.OK || !strings.Contains(stderr, "4 added") {
		t.Fatalf("first import: exit %d\n%s", code, stderr)
	}
	if !strings.Contains(stderr, "api_key") || strings.Contains(stderr, planted) {
		t.Errorf("the summary should say a key was redacted, without printing it:\n%s", stderr)
	}
	code, _, stderr = run(t, env, "import", "--store", dst, fixtures)
	if code != exit.OK || !strings.Contains(stderr, "0 added") || !strings.Contains(stderr, "4 already") {
		t.Fatalf("second import: exit %d\n%s", code, stderr)
	}
	if out := listJSON(t, dst); out.Total != 4 {
		t.Errorf("%d cases after importing twice, want 4", out.Total)
	}

	raw, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte(planted)) || bytes.Contains(raw, []byte("Pl4nted9")) {
		t.Error("the planted key is in the store")
	}
	after := exportOf(t, dst, env)
	if strings.Contains(after, planted) || !strings.Contains(after, "Cancel order 7 using [REDACTED:api_key]") ||
		!strings.Contains(after, `"tags":["[REDACTED:api_key]","billing","smoke"]`) {
		t.Errorf("the edited case was not redacted on import:\n%s", after)
	}
	// The canonical view was rebuilt from the redacted request, not taken
	// from the file.
	if got := listJSON(t, dst, "--text", "using [REDACTED:api_key]"); got.Total != 1 {
		t.Errorf("the redacted text is not what the canonical view holds (%d matches)", got.Total)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 2 {
		t.Errorf("files left beside the store: %v", entries)
	}
}

func TestImportRefusesABadFileAndImportsNothing(t *testing.T) {
	src := seedStore(t)
	env := stateIn(t)
	good := exportOf(t, src, env)
	lines := strings.SplitAfter(good, "\n")
	for name, tc := range map[string]struct {
		file     string
		mentions string
	}{
		"not JSON":                 {lines[0] + "{\"provider\": \"anthropic\", oops\n" + lines[1], "line 2"},
		"unknown provider":         {lines[0] + strings.Replace(lines[1], `"provider":"`, `"provider":"x`, 1), "line 2"},
		"no request":               {lines[0] + lines[1] + `{"provider":"anthropic","model":"m","response":{}}` + "\n", "line 3"},
		"request that is cut":      {strings.Replace(lines[0], `"request":{`, `"request":{"cut":`, 1)[:len(lines[0])/2] + "\n", "line 1"},
		"a JSON array, not a case": {"[1,2,3]\n", "line 1"},
	} {
		dir := t.TempDir()
		fixtures, dst := filepath.Join(dir, "cases.jsonl"), filepath.Join(dir, "cases.db")
		if err := os.WriteFile(fixtures, []byte(tc.file), 0o600); err != nil {
			t.Fatal(err)
		}
		code, stdout, stderr := run(t, env, "import", "--store", dst, fixtures)
		if code != exit.Runtime || stdout != "" || !strings.Contains(stderr, tc.mentions) || strings.Contains(stderr, "Usage:") {
			t.Errorf("%s: exit %d, stderr %q", name, code, stderr)
		}
		if strings.Contains(stderr, "parcel") || strings.Contains(stderr, "careful assistant") {
			t.Errorf("%s: the error quotes the file's content:\n%s", name, stderr)
		}
		if _, err := os.Stat(dst); !os.IsNotExist(err) {
			t.Errorf("%s: a store was created for a file that could not be imported", name)
		}
	}

	// Blank lines and a missing final newline are fine.
	dir := t.TempDir()
	fixtures := filepath.Join(dir, "cases.jsonl")
	if err := os.WriteFile(fixtures, []byte("\n"+lines[0]+"\n\n"+strings.TrimSuffix(lines[1], "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := run(t, env, "import", "--store", filepath.Join(dir, "cases.db"), fixtures); code != exit.OK || !strings.Contains(stderr, "2 added") {
		t.Errorf("exit %d\n%s", code, stderr)
	}

	for _, bad := range [][]string{
		{"import", "--store", filepath.Join(dir, "x.db")},                     // no file
		{"import", "--store", filepath.Join(dir, "x.db"), fixtures, fixtures}, // two files
		{"import", fixtures}, // no store
		{"export"},           // no store
		{"export", "--store", filepath.Join(dir, "missing.db")},                             // nothing to export
		{"import", "--store", filepath.Join(dir, "x.db"), filepath.Join(dir, "nope.jsonl")}, // no such file
	} {
		if code, _, stderr := run(t, env, bad...); code != exit.Usage {
			t.Errorf("%v: exit %d\n%s", bad, code, stderr)
		}
	}
}
