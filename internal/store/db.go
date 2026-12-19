// Package store persists llmtap's data in SQLite: the golden store of
// captured cases, which is meant to be committed, and the run store of
// replay results, which is not.
//
// The driver is modernc.org/sqlite, which is pure Go, so llmtap builds
// with CGO_ENABLED=0.
package store

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	_ "modernc.org/sqlite" // registers the "sqlite" driver

	"github.com/solasamuel/llmtap/internal/exit"
)

// Mode says how a store is opened.
type Mode int

const (
	// ReadWrite creates the store if it is missing and upgrades its schema
	// if it is old.
	ReadWrite Mode = iota
	// ReadOnly reads an existing store and changes nothing: not its
	// contents, not its schema, and no file beside it.
	ReadOnly
)

// SQLite application ids. They tell llmtap's two kinds of store apart from
// each other and from any other SQLite file.
const (
	appIDGolden int32 = 0x4c544743 // "LTGC"
	appIDRuns   int32 = 0x4c545252 // "LTRR"
)

// readers is the size of the reader pool. With a write-ahead log readers do
// not wait for the writer.
const readers = 4

//go:embed migrations
var migrationFiles embed.FS

// schema is one kind of store: what it is called, how its files are
// recognised, and the migrations that build it. The schema version is the
// number of migrations applied, kept in PRAGMA user_version.
type schema struct {
	kind       string
	appID      int32
	migrations []string
}

var goldenSchema = schema{kind: "golden", appID: appIDGolden, migrations: mustMigrations("golden")}

// mustMigrations reads migrations/<dir>/*.sql in name order.
func mustMigrations(dir string) []string {
	names, err := fs.Glob(migrationFiles, "migrations/"+dir+"/*.sql")
	if err != nil || len(names) == 0 {
		panic(fmt.Sprintf("store: no embedded migrations for %s (%v)", dir, err))
	}
	sort.Strings(names)
	out := make([]string, len(names))
	for i, name := range names {
		b, err := migrationFiles.ReadFile(name)
		if err != nil {
			panic(err)
		}
		out[i] = string(b)
	}
	return out
}

// db is an open store: one writer connection, because SQLite has one
// writer, and a small pool of connections that can only read.
type db struct {
	path string
	w    *sql.DB // nil when read-only
	r    *sql.DB

	once     sync.Once
	closeErr error
}

func dsn(path string, params ...string) string {
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(path)}
	return u.String() + "?" + strings.Join(params, "&")
}

const busy = "_pragma=busy_timeout(5000)"

// open opens the store at path as schema s.
//
// A store is in write-ahead-log mode while it is open for writing and is
// switched back to a single file when it is closed (see close), so a store
// at rest has no -wal or -shm beside it and can be read without creating
// either.
func open(ctx context.Context, path string, mode Mode, s schema) (*db, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, exit.Usagef("%s: %v", path, err)
	}
	// Look before touching: a file that is not this kind of store, or one
	// from a newer llmtap, is refused without a byte of it changing.
	version, exists, err := inspect(ctx, abs, path, s)
	if err != nil {
		return nil, err
	}
	d := &db{path: path}
	if mode == ReadOnly {
		switch {
		case !exists:
			return nil, exit.Usagef("%s: there is no %s store at this path", path, s.kind)
		case version < len(s.migrations):
			return nil, exit.Usagef("%s: the store has an older schema (v%d) than this llmtap uses (v%d); it is upgraded the next time a command that writes to it, such as `llmtap record`, opens it", path, version, len(s.migrations))
		}
		d.r, err = sql.Open("sqlite", dsn(abs, "mode=ro", busy, "_pragma=query_only(1)"))
		if err != nil {
			return nil, exit.Runtimef("%s: %v", path, err)
		}
		d.r.SetMaxOpenConns(readers)
		if err := d.r.PingContext(ctx); err != nil {
			_ = d.r.Close()
			return nil, exit.Runtimef("%s: %v", path, err)
		}
		return d, nil
	}

	// synchronous=NORMAL: with a write-ahead log a power cut can lose the
	// last few commits but cannot corrupt the store.
	d.w, err = sql.Open("sqlite", dsn(abs, "_txlock=immediate", busy,
		"_pragma=journal_mode(WAL)", "_pragma=synchronous(NORMAL)", "_pragma=foreign_keys(1)"))
	if err != nil {
		return nil, exit.Runtimef("%s: %v", path, err)
	}
	d.w.SetMaxOpenConns(1)
	if err := d.w.PingContext(ctx); err != nil {
		_ = d.w.Close()
		return nil, exit.Runtimef("%s: cannot open the %s store: %v", path, s.kind, err)
	}
	if err := migrate(ctx, d.w, version, s); err != nil {
		_ = d.closeWriter(ctx)
		return nil, exit.Runtimef("%s: %v", path, err)
	}
	d.r, err = sql.Open("sqlite", dsn(abs, busy, "_pragma=query_only(1)"))
	if err != nil {
		_ = d.closeWriter(ctx)
		return nil, exit.Runtimef("%s: %v", path, err)
	}
	d.r.SetMaxOpenConns(readers)
	return d, nil
}

// inspect reads what kind of file is at path, without changing it. It
// reports the schema version and whether a store exists there at all.
func inspect(ctx context.Context, abs, shown string, s schema) (version int, exists bool, err error) {
	info, err := os.Stat(abs)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return 0, false, nil
	case err != nil:
		return 0, false, exit.Runtimef("%s: %v", shown, err)
	case info.IsDir():
		return 0, false, exit.Usagef("%s: is a directory, not a %s store", shown, s.kind)
	case info.Size() == 0:
		return 0, false, nil // an empty file is a store that has not been created yet
	}
	probe, err := sql.Open("sqlite", dsn(abs, "mode=ro", busy))
	if err != nil {
		return 0, false, exit.Runtimef("%s: %v", shown, err)
	}
	defer func() { _ = probe.Close() }()
	var appID int32
	var tables int
	if err := probe.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master").Scan(&tables); err != nil {
		if strings.Contains(err.Error(), "not a database") {
			return 0, false, exit.Usagef("%s: not an llmtap %s store (it is not a SQLite database)", shown, s.kind)
		}
		return 0, false, exit.Runtimef("%s: %v", shown, err)
	}
	if err := probe.QueryRowContext(ctx, "PRAGMA application_id").Scan(&appID); err != nil {
		return 0, false, exit.Runtimef("%s: %v", shown, err)
	}
	if err := probe.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return 0, false, exit.Runtimef("%s: %v", shown, err)
	}
	switch {
	case appID == 0 && tables == 0 && version == 0:
		return 0, false, nil // a SQLite file with nothing in it
	case appID != s.appID:
		other := "it is some other SQLite database"
		switch appID {
		case appIDGolden:
			other = "it is an llmtap golden store"
		case appIDRuns:
			other = "it is an llmtap run store"
		}
		return 0, false, exit.Usagef("%s: not an llmtap %s store (%s)", shown, s.kind, other)
	case version > len(s.migrations):
		return 0, false, exit.Usagef("%s: the store was written by a newer llmtap (schema v%d; this llmtap knows up to v%d): upgrade llmtap to use it", shown, version, len(s.migrations))
	}
	return version, true, nil
}

// migrate applies the migrations after version, each in its own
// transaction together with the version bump, so a migration either
// happens completely or not at all.
func migrate(ctx context.Context, w *sql.DB, version int, s schema) error {
	for v := version; v < len(s.migrations); v++ {
		tx, err := w.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("schema v%d: %w", v+1, err)
		}
		steps := []string{s.migrations[v], fmt.Sprintf("PRAGMA user_version = %d", v+1)}
		if v == 0 {
			steps = append(steps, fmt.Sprintf("PRAGMA application_id = %d", s.appID))
		}
		for _, step := range steps {
			if _, err := tx.ExecContext(ctx, step); err != nil {
				_ = tx.Rollback()
				return fmt.Errorf("schema v%d: %w", v+1, err)
			}
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("schema v%d: %w", v+1, err)
		}
	}
	return nil
}

// close releases the store. Closing twice is safe.
func (d *db) close() error {
	d.once.Do(func() {
		if d.r != nil {
			d.closeErr = d.r.Close()
		}
		if d.w != nil {
			if err := d.closeWriter(context.Background()); err != nil && d.closeErr == nil {
				d.closeErr = err
			}
		}
	})
	return d.closeErr
}

// closeWriter folds the write-ahead log back into the main file and leaves
// write-ahead-log mode, so what is left is one file. Both steps are best
// effort: if another process has the store open they do nothing, and that
// process does them when it closes.
func (d *db) closeWriter(ctx context.Context) error {
	var mode string
	_, _ = d.w.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
	_ = d.w.QueryRowContext(ctx, "PRAGMA journal_mode = DELETE").Scan(&mode)
	return d.w.Close()
}
