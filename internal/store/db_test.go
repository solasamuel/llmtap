package store

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/solasamuel/llmtap/internal/exit"
)

var ctx = context.Background()

func openGolden(t *testing.T, path string, mode Mode) *Golden {
	t.Helper()
	g, err := OpenGolden(ctx, path, mode)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close() })
	return g
}

func wantUsage(t *testing.T, err error, mentions string) {
	t.Helper()
	if err == nil {
		t.Fatal("no error")
	}
	if k, ok := exit.KindOf(err); !ok || k != exit.KindUsage {
		t.Errorf("error %q is not a usage error (exit 2)", err)
	}
	if !strings.Contains(err.Error(), mentions) {
		t.Errorf("error %q does not mention %q", err, mentions)
	}
}

func pragma(t *testing.T, g *Golden, name string) string {
	t.Helper()
	var v string
	if err := g.db.w.QueryRowContext(ctx, "PRAGMA "+name).Scan(&v); err != nil {
		t.Fatalf("PRAGMA %s: %v", name, err)
	}
	return v
}

// TC-065: opening a new path creates the schema and sets the pragmas
// (AC5.1.1, AC5.1.2).
func TestOpenCreatesSchemaWithPragmas(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cases.db")
	g := openGolden(t, path, ReadWrite)

	for name, want := range map[string]string{
		"journal_mode": "wal",
		"busy_timeout": "5000",
		"foreign_keys": "1",
		"synchronous":  "1", // NORMAL
	} {
		if got := pragma(t, g, name); got != want {
			t.Errorf("PRAGMA %s = %s, want %s", name, got, want)
		}
	}
	if got, want := pragma(t, g, "user_version"), strconv.Itoa(len(goldenSchema.migrations)); got != want {
		t.Errorf("user_version = %s, want %s", got, want)
	}
	if v, err := g.SchemaVersion(ctx); err != nil || v != len(goldenSchema.migrations) {
		t.Errorf("SchemaVersion = %d, %v; want %d", v, err, len(goldenSchema.migrations))
	}
	for _, table := range []string{"cases", "meta"} {
		var n int
		if err := g.db.r.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?", table).Scan(&n); err != nil || n != 1 {
			t.Errorf("table %s: found %d, %v", table, n, err)
		}
	}
	if n := g.db.w.Stats().MaxOpenConnections; n != 1 {
		t.Errorf("the writer pool allows %d connections, want exactly 1", n)
	}
	if n := g.db.r.Stats().MaxOpenConnections; n < 2 {
		t.Errorf("the reader pool allows %d connections, want several", n)
	}
	// The reader pool cannot write, whatever SQL it is handed.
	if _, err := g.db.r.ExecContext(ctx, "INSERT INTO meta(key, value) VALUES ('x', 'y')"); err == nil {
		t.Error("a write through the reader pool succeeded")
	}
}

// TC-066: a migration keeps existing rows, and one that fails part-way
// leaves the store exactly as it was (AC5.1.3).
func TestMigrationPreservesDataAndRollsBack(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.db")
	v1 := schema{kind: "golden", appID: appIDGolden, migrations: []string{
		`CREATE TABLE cases (id INTEGER PRIMARY KEY, model TEXT NOT NULL);`,
	}}
	d, err := open(ctx, path, ReadWrite, v1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.w.ExecContext(ctx, `INSERT INTO cases(model) VALUES ('a'), ('b'), ('c')`); err != nil {
		t.Fatal(err)
	}
	if err := d.close(); err != nil {
		t.Fatal(err)
	}

	v2 := v1
	v2.migrations = append(append([]string{}, v1.migrations...),
		`ALTER TABLE cases ADD COLUMN note TEXT NOT NULL DEFAULT 'kept'; CREATE INDEX cases_model ON cases(model);`)
	d, err = open(ctx, path, ReadWrite, v2)
	if err != nil {
		t.Fatal(err)
	}
	var n, version int
	if err := d.r.QueryRowContext(ctx, `SELECT count(*) FROM cases WHERE note = 'kept'`).Scan(&n); err != nil || n != 3 {
		t.Errorf("rows after the migration: %d, %v; want 3", n, err)
	}
	if err := d.r.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil || version != 2 {
		t.Errorf("user_version = %d, %v; want 2", version, err)
	}
	if err := d.close(); err != nil {
		t.Fatal(err)
	}

	// v3 does real work and then fails. Nothing of it may stay.
	v3 := v2
	v3.migrations = append(append([]string{}, v2.migrations...),
		`CREATE TABLE half_done (id INTEGER); DELETE FROM cases; INSERT INTO no_such_table VALUES (1);`)
	if _, err := open(ctx, path, ReadWrite, v3); err == nil {
		t.Fatal("a failing migration was reported as success")
	}
	d, err = open(ctx, path, ReadWrite, v2)
	if err != nil {
		t.Fatalf("the store does not open after a failed migration: %v", err)
	}
	defer func() { _ = d.close() }()
	if err := d.r.QueryRowContext(ctx, `SELECT count(*) FROM cases`).Scan(&n); err != nil || n != 3 {
		t.Errorf("rows after the failed migration: %d, %v; want 3", n, err)
	}
	if err := d.r.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE name = 'half_done'`).Scan(&n); err != nil || n != 0 {
		t.Errorf("the failed migration left a table behind (%d, %v)", n, err)
	}
	if err := d.r.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil || version != 2 {
		t.Errorf("user_version = %d, %v; want 2", version, err)
	}
}

// TC-067: a store written by a newer llmtap is refused, in both modes, and
// is not changed (AC5.1.3).
func TestNewerStoreIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cases.db")
	g := openGolden(t, path, ReadWrite)
	if _, err := g.db.w.ExecContext(ctx, "PRAGMA user_version = 99"); err != nil {
		t.Fatal(err)
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []Mode{ReadWrite, ReadOnly} {
		_, err := OpenGolden(ctx, path, mode)
		wantUsage(t, err, "upgrade llmtap")
		if !strings.Contains(err.Error(), "99") {
			t.Errorf("error %q does not name the store's version", err)
		}
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Error("refusing the store changed it")
	}
}

func TestReopeningKeepsTheSchemaAndData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cases.db")
	g := openGolden(t, path, ReadWrite)
	if _, err := g.db.w.ExecContext(ctx, "INSERT INTO meta(key, value) VALUES ('probe', 'here')"); err != nil {
		t.Fatal(err)
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	g = openGolden(t, path, ReadWrite)
	var v string
	if err := g.db.r.QueryRowContext(ctx, "SELECT value FROM meta WHERE key = 'probe'").Scan(&v); err != nil || v != "here" {
		t.Errorf("value = %q, %v", v, err)
	}
}

// A closed store is one file: no -wal or -shm beside it, so it can be
// committed as it is.
func TestClosedStoreIsASingleFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cases.db")
	g := openGolden(t, path, ReadWrite)
	if _, err := g.db.w.ExecContext(ctx, "INSERT INTO meta(key, value) VALUES ('probe', 'here')"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + "-wal"); err != nil {
		t.Errorf("an open store is expected to be in WAL mode: %v", err)
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	if got := names(t, dir); len(got) != 1 || got[0] != "cases.db" {
		t.Errorf("files after Close: %v, want only cases.db", got)
	}
	if err := g.Close(); err != nil {
		t.Errorf("a second Close: %v", err)
	}
}

// T5.5.2: read-only mode reads a store without changing a byte of it or
// leaving a file beside it, and refuses to write (AC5.5.1).
func TestReadOnlyLeavesTheStoreUntouched(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cases.db")
	g := openGolden(t, path, ReadWrite)
	if _, err := g.db.w.ExecContext(ctx, "INSERT INTO meta(key, value) VALUES ('probe', 'here')"); err != nil {
		t.Fatal(err)
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	ro := openGolden(t, path, ReadOnly)
	var v string
	if err := ro.db.r.QueryRowContext(ctx, "SELECT value FROM meta WHERE key = 'probe'").Scan(&v); err != nil || v != "here" {
		t.Errorf("value = %q, %v", v, err)
	}
	if ro.db.w != nil {
		t.Error("a read-only store has a writer")
	}
	if _, err := ro.db.r.ExecContext(ctx, "DELETE FROM meta"); err == nil {
		t.Error("a write to a read-only store succeeded")
	}
	if got := names(t, dir); len(got) != 1 {
		t.Errorf("files while open read-only: %v, want only cases.db", got)
	}
	if err := ro.Close(); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Error("reading the store changed it")
	}
	if got := names(t, dir); len(got) != 1 {
		t.Errorf("files after a read-only session: %v, want only cases.db", got)
	}
}

func TestReadOnlyNeedsAnExistingStore(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "missing.db")
	_, err := OpenGolden(ctx, path, ReadOnly)
	wantUsage(t, err, "missing.db")
	if got := names(t, dir); len(got) != 0 {
		t.Errorf("a failed read-only open created %v", got)
	}
}

func TestReadOnlyRefusesAnOlderSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	old := schema{kind: "golden", appID: appIDGolden, migrations: []string{`CREATE TABLE cases (id INTEGER PRIMARY KEY);`}}
	d, err := open(ctx, path, ReadWrite, old)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.close(); err != nil {
		t.Fatal(err)
	}
	newer := old
	newer.migrations = append(append([]string{}, old.migrations...), `CREATE TABLE more (id INTEGER);`)
	_, err = open(ctx, path, ReadOnly, newer)
	wantUsage(t, err, "older")
}

func TestOpenRefusesWhatIsNotAStore(t *testing.T) {
	dir := t.TempDir()

	text := filepath.Join(dir, "notes.txt")
	if err := os.WriteFile(text, bytes.Repeat([]byte("not a database\n"), 200), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []Mode{ReadWrite, ReadOnly} {
		_, err := OpenGolden(ctx, text, mode)
		wantUsage(t, err, "notes.txt")
	}
	if b, _ := os.ReadFile(text); !bytes.HasPrefix(b, []byte("not a database")) {
		t.Error("the file that is not a store was changed")
	}

	// Some other application's SQLite file.
	other := filepath.Join(dir, "other.db")
	foreign := schema{kind: "other", appID: 0x01020304, migrations: []string{`CREATE TABLE things (id INTEGER);`}}
	d, err := open(ctx, other, ReadWrite, foreign)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.close(); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []Mode{ReadWrite, ReadOnly} {
		_, err := OpenGolden(ctx, other, mode)
		wantUsage(t, err, "golden store")
	}

	_, err = OpenGolden(ctx, filepath.Join(dir, "no-such-dir", "cases.db"), ReadWrite)
	if err == nil {
		t.Fatal("opening a store in a missing directory succeeded")
	}
	if !strings.Contains(err.Error(), "no-such-dir") {
		t.Errorf("error %q does not name the path", err)
	}
}

// A path with characters that mean something in a URI is still just a path.
func TestOpenTakesAwkwardPaths(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a dir with spaces & a ?mark#hash%41")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "cases.db")
	g := openGolden(t, path, ReadWrite)
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("the store was not created where asked: %v", err)
	}
	if g.Path() != path {
		t.Errorf("Path() = %q", g.Path())
	}
}

func names(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}
