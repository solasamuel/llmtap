package store

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"io"

	"github.com/solasamuel/llmtap/internal/jsonx"
	"github.com/solasamuel/llmtap/internal/redact"
)

// Export writes every case as one line of JSON and returns how many it
// wrote. The output depends only on the cases: they are ordered by request
// hash and copy number, fields are in a fixed order, and the store's row
// ids, which differ from store to store, are left out. Two stores holding
// the same cases export the same bytes, so the file diffs line by line.
func (g *Golden) Export(ctx context.Context, w io.Writer) (int, error) {
	return g.ExportOf(ctx, w, Filter{})
}

// ExportOf is Export for the cases a filter selects. The filter's limit
// and offset are not used.
func (g *Golden) ExportOf(ctx context.Context, w io.Writer, f Filter) (int, error) {
	where, args, err := f.where()
	if err != nil {
		return 0, err
	}
	rows, err := g.db.r.QueryContext(ctx, selectCase+where+` ORDER BY request_hash, copy`, args...)
	if err != nil {
		return 0, err
	}
	defer func() { _ = rows.Close() }()
	n := 0
	for rows.Next() {
		c, err := scanCase(rows)
		if err != nil {
			return n, err
		}
		c.ID = 0
		line, err := jsonx.Marshal(c)
		if err != nil {
			return n, fmt.Errorf("store: encode case %s: %w", c.RequestHash, err)
		}
		if _, err := w.Write(append(bytes.TrimRight(line, "\n"), '\n')); err != nil {
			return n, err
		}
		n++
	}
	return n, rows.Err()
}

// ImportStats says what an import did.
type ImportStats struct {
	Added    int // cases that were not in the store
	Existing int // cases already there, left as they were
}

const importCase = `INSERT INTO cases (` + caseColumns + `)
VALUES (` + casePlaceholders + `)
ON CONFLICT (request_hash, copy) DO NOTHING`

// ImportCases stores exported cases, in one transaction. Unlike SaveCases
// it keeps what the export recorded about each case (its hit count, copy
// number, tags and capture time), and a case already in the store, by
// request hash and copy number, is left untouched: importing a file twice
// changes nothing the second time.
//
// It takes redact.Redacted like every other way into the store, so the
// caller has to put each line through redaction again first.
func (g *Golden) ImportCases(ctx context.Context, cases []redact.Redacted) (ImportStats, error) {
	if g.db.w == nil {
		return ImportStats{}, errReadOnly
	}
	rows := make([]row, len(cases))
	for i, r := range cases {
		c := r.Case()
		tags, err := CleanTags(c.Tags)
		if err == nil {
			rows[i], err = toRow(c, tags)
		}
		if err != nil {
			return ImportStats{}, fmt.Errorf("case %d of %d: %w", i+1, len(cases), err)
		}
	}
	var stats ImportStats
	err := g.write(ctx, func(tx *sql.Tx) error {
		insert, err := tx.PrepareContext(ctx, importCase)
		if err != nil {
			return err
		}
		defer func() { _ = insert.Close() }()
		for _, r := range rows {
			if err := r.resolve(ctx, tx); err != nil {
				return err
			}
			res, err := insert.ExecContext(ctx, r.args...)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				stats.Added++
			} else {
				stats.Existing++
			}
		}
		return nil
	})
	if err != nil {
		return ImportStats{}, fmt.Errorf("store: import cases: %w", err)
	}
	return stats, nil
}
