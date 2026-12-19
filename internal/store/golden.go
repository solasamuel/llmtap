package store

import "context"

// Golden is the store of captured cases.
type Golden struct {
	db *db
}

// OpenGolden opens the golden store at path. Errors the user can fix by
// naming a different file or upgrading llmtap are usage errors (exit 2).
func OpenGolden(ctx context.Context, path string, mode Mode) (*Golden, error) {
	d, err := open(ctx, path, mode, goldenSchema)
	if err != nil {
		return nil, err
	}
	return &Golden{db: d}, nil
}

// Path is the path the store was opened with.
func (g *Golden) Path() string { return g.db.path }

// Close releases the store. A store opened for writing is left as a single
// file with no -wal or -shm beside it.
func (g *Golden) Close() error { return g.db.close() }

// SchemaVersion is the schema version of the open store.
func (g *Golden) SchemaVersion(ctx context.Context) (int, error) {
	var v int
	err := g.db.r.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v)
	return v, err
}
