package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/solasamuel/llmtap/internal/jsonx"
	"github.com/solasamuel/llmtap/internal/model"
)

// maxServedField bounds each text part of a served identity, in bytes.
const maxServedField = 1024

func hexOrEmpty(s string) bool {
	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return len(s) <= 64
}

// servedJSON selects a served identity as the JSON of model.ServedModel.
const servedJSON = `SELECT json_object('served_name', s.served_name, 'file_base', s.file_base, 'file_size', s.file_size,
  'n_params', s.n_params, 'build', s.build, 'chat_template_sha256', s.chat_template_sha256, 'gguf_sha256', s.gguf_sha256)
  FROM served_models AS s`

// servedID returns the row of an identity, adding it if it is new. Rows
// are compared with IS, so an unknown size is one identity and not a new
// one every time.
func servedID(ctx context.Context, tx *sql.Tx, s model.ServedModel) (int64, error) {
	var size, params any
	if s.FileSize != nil {
		size = *s.FileSize
	}
	if s.NParams != nil {
		params = *s.NParams
	}
	var id int64
	var known sql.NullInt64
	err := tx.QueryRowContext(ctx, `SELECT id, n_params FROM served_models
WHERE served_name = ? AND file_base = ? AND file_size IS ? AND build = ? AND chat_template_sha256 = ? AND gguf_sha256 = ?`,
		s.ServedName, s.FileBase, size, s.Build, s.ChatTemplateSHA256, s.GGUFSHA256).Scan(&id, &known)
	switch {
	case err == nil:
		if !known.Valid && params != nil {
			_, err = tx.ExecContext(ctx, `UPDATE served_models SET n_params = ? WHERE id = ?`, params, id)
		}
		return id, err
	case !errors.Is(err, sql.ErrNoRows):
		return 0, err
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO served_models (served_name, file_base, file_size, n_params, build, chat_template_sha256, gguf_sha256)
VALUES (?, ?, ?, ?, ?, ?, ?)`, s.ServedName, s.FileBase, size, params, s.Build, s.ChatTemplateSHA256, s.GGUFSHA256)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// ServedCount is an identity cases were captured under, and how many.
type ServedCount struct {
	Identity model.ServedModel `json:"identity"`
	Cases    int               `json:"cases"`
}

// ServedModels lists the identities the store holds, in the order they
// were first seen, each with the number of cases captured under it.
func (g *Golden) ServedModels(ctx context.Context) ([]ServedCount, error) {
	rows, err := g.db.r.QueryContext(ctx, `SELECT (`+servedJSON+` WHERE s.id = m.id), (SELECT count(*) FROM cases WHERE served_model = m.id)
FROM served_models AS m ORDER BY m.id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []ServedCount{}
	for rows.Next() {
		var doc string
		var sc ServedCount
		if err := rows.Scan(&doc, &sc.Cases); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(doc), &sc.Identity); err != nil {
			return nil, err
		}
		out = append(out, sc)
	}
	return out, rows.Err()
}

// identityColumn is an identity as a column value: NULL when there is none.
func identityColumn(s *model.ServedModel) (any, error) {
	if s == nil {
		return nil, nil
	}
	b, err := jsonx.Marshal(s)
	if err != nil {
		return nil, err
	}
	return string(bytes.TrimSpace(b)), nil
}

func scanIdentity(col sql.NullString) (*model.ServedModel, error) {
	if !col.Valid {
		return nil, nil
	}
	var s model.ServedModel
	if err := json.Unmarshal([]byte(col.String), &s); err != nil {
		return nil, err
	}
	return &s, nil
}

// ServedTimings are the timings stored for the cases captured under one
// served identity.
type ServedTimings struct {
	Identity model.ServedModel
	Timings  []model.Timings
}

// ServedTimings lists, for each served identity with at least one timed
// case, the timings of its cases, oldest first. It reads no request or
// response.
func (g *Golden) ServedTimings(ctx context.Context) ([]ServedTimings, error) {
	rows, err := g.db.r.QueryContext(ctx, `SELECT c.served_model, (`+servedJSON+` WHERE s.id = c.served_model), c.timings
FROM cases AS c WHERE c.served_model IS NOT NULL AND c.timings IS NOT NULL ORDER BY c.served_model, c.id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []ServedTimings
	last := int64(-1)
	for rows.Next() {
		var id int64
		var identity, timings string
		if err := rows.Scan(&id, &identity, &timings); err != nil {
			return nil, err
		}
		if id != last {
			var st ServedTimings
			if err := json.Unmarshal([]byte(identity), &st.Identity); err != nil {
				return nil, err
			}
			out, last = append(out, st), id
		}
		var t model.Timings
		if err := json.Unmarshal([]byte(timings), &t); err != nil {
			return nil, err
		}
		out[len(out)-1].Timings = append(out[len(out)-1].Timings, t)
	}
	return out, rows.Err()
}
