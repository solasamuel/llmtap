package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/solasamuel/llmtap/internal/jsonx"
	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/redact"
)

// ErrNotFound reports that the store has no such row.
var ErrNotFound = errors.New("not found")

// errReadOnly is returned by every write to a store opened ReadOnly.
var errReadOnly = errors.New("store: the store is open read-only")

// SaveOptions says how cases are stored.
type SaveOptions struct {
	// NoDedup stores every exchange, even one whose request is already in
	// the store. The copies share a request hash and differ in Case.Copy.
	NoDedup bool
	// Tags label the stored cases. A duplicate keeps the tags of the case
	// already stored.
	Tags []string
}

// Saved says what became of a case handed to SaveCases.
type Saved struct {
	ID int64
	// Duplicate is set when the request was already stored: nothing was
	// added, and the stored case's hit count went up by one.
	Duplicate bool
}

// maxTag is the longest tag accepted, in bytes.
const maxTag = 64

// CleanTags validates tags and returns them sorted, without repeats. A tag
// is up to 64 bytes with no spaces, commas or control characters.
func CleanTags(tags []string) ([]string, error) {
	out := make([]string, 0, len(tags))
	for _, tag := range tags {
		switch {
		case tag == "":
			return nil, errors.New("store: a tag must not be empty")
		case len(tag) > maxTag:
			return nil, fmt.Errorf("store: tag %q is longer than %d bytes", tag[:maxTag]+"…", maxTag)
		case strings.ContainsFunc(tag, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) || r == ',' }):
			return nil, fmt.Errorf("store: tag %q must not contain spaces or commas", tag)
		}
		out = append(out, tag)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// timeLayout is how times are stored: UTC, fixed width, so that text order
// is time order.
const timeLayout = "2006-01-02T15:04:05.000000000Z"

func formatTime(t time.Time) string { return t.UTC().Format(timeLayout) }

func parseTime(s string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, s)
	return t.UTC(), err
}

const caseColumns = `request_hash, copy, captured_at, provider, endpoint, model, prompt_fp, stream,
  headers, params, request, canonical, response, output, latency_ms, ttfb_ms,
  input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, cost_usd, hit_count, tags, route, timings, served_model, egress, agent`

// casePlaceholders has one placeholder for each of caseColumns.
const casePlaceholders = `?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?`

const insertCase = `INSERT INTO cases (` + caseColumns + `)
VALUES (` + casePlaceholders + `)
ON CONFLICT (request_hash, copy) DO UPDATE SET hit_count = hit_count + 1
RETURNING id, hit_count`

// row is a case in the form it is stored.
type row struct {
	args []any // in caseColumns order; servedArg is the served identity's row id
	// served is the identity the case was captured under. Its row id is
	// found, or made, inside the transaction that stores the case.
	served *model.ServedModel
}

// resolve fills in the row id of the case's served identity.
func (r *row) resolve(ctx context.Context, tx *sql.Tx) error {
	if r.served == nil {
		return nil
	}
	id, err := servedID(ctx, tx, *r.served)
	if err != nil {
		return err
	}
	r.args[len(r.args)-3] = id // served_model; the egress marker and the agent follow it
	return nil
}

// toRow encodes a case. The prompt fingerprint is derived here, from the
// redacted system prompt, so it always agrees with what is stored.
func toRow(c model.Case, tags []string) (row, error) {
	if c.RequestHash == "" || c.Provider == "" || len(c.Request) == 0 || len(c.Response) == 0 {
		return row{}, errors.New("store: not a redacted case (it has no request hash, provider, request or response)")
	}
	if c.Copy < 0 || c.HitCount < 0 {
		return row{}, errors.New("store: a case's copy number and hit count cannot be negative")
	}
	headers, params := c.Headers, c.Params
	if headers == nil {
		headers = map[string][]string{}
	}
	if params == nil {
		params = map[string]json.RawMessage{}
	}
	if tags == nil {
		tags = []string{}
	}
	enc := make([]string, 0, 5)
	for _, v := range []any{headers, params, c.Canonical, c.Output, tags} {
		b, err := jsonx.Marshal(v)
		if err != nil {
			return row{}, fmt.Errorf("store: encode case: %w", err)
		}
		enc = append(enc, string(b))
	}
	var cost any
	if c.CostUSD != nil {
		cost = *c.CostUSD
	}
	hits := max(c.HitCount, 1)
	timings, err := timingsColumn(c.Timings)
	if err != nil {
		return row{}, fmt.Errorf("store: encode case: %w", err)
	}
	route := c.RouteName()
	if !model.ValidRouteName(route) {
		return row{}, errors.New("store: a case's route must be at most 64 characters of a-z, 0-9 and -")
	}
	if s := c.ServedModel; s != nil && (len(s.ServedName) > maxServedField || len(s.FileBase) > maxServedField || len(s.Build) > maxServedField ||
		strings.ContainsAny(s.FileBase, `/\`) || !hexOrEmpty(s.ChatTemplateSHA256) || !hexOrEmpty(s.GGUFSHA256)) {
		return row{}, errors.New("store: a served identity holds a name, a file name without a directory, a build and hashes in hex")
	}
	if c.Agent != "" && !model.ValidAgent(c.Agent) {
		return row{}, errors.New("store: a case's agent must be at most 64 letters, digits, '.', '_' and '-'")
	}
	egress := "any"
	switch c.Egress {
	case "", "any":
	case model.EgressLocal:
		egress = model.EgressLocal
	default:
		return row{}, errors.New("store: a case's egress marker is local, or nothing")
	}
	return row{served: c.ServedModel, args: []any{
		c.RequestHash, c.Copy, formatTime(c.CapturedAt), c.Provider, c.Endpoint, c.Model,
		model.PromptFingerprint(c.Canonical.SystemText()), c.Stream,
		enc[0], enc[1], string(c.Request), enc[2], string(c.Response), enc[3], c.LatencyMs, c.TTFBMs,
		tokens(c.Usage, c.Usage.InputTokens), tokens(c.Usage, c.Usage.OutputTokens),
		tokens(c.Usage, c.Usage.CacheReadTokens), tokens(c.Usage, c.Usage.CacheWriteTokens), cost, hits, enc[4], route, timings, nil, egress, c.Agent,
	}}, nil
}

// SaveCase stores one case. See SaveCases.
func (g *Golden) SaveCase(ctx context.Context, r redact.Redacted, o SaveOptions) (Saved, error) {
	saved, err := g.SaveCases(ctx, []redact.Redacted{r}, o)
	if err != nil {
		return Saved{}, err
	}
	return saved[0], nil
}

// SaveCases stores a batch of cases in one transaction: all of them, or on
// any error none. It takes redact.Redacted and nothing else, and only
// internal/redact can make one, so nothing unredacted can be stored.
//
// A request already in the store is not stored again: its hit count goes
// up and the first response is kept. SaveOptions.NoDedup turns that off.
func (g *Golden) SaveCases(ctx context.Context, cases []redact.Redacted, o SaveOptions) ([]Saved, error) {
	if g.db.w == nil {
		return nil, errReadOnly
	}
	tags, err := CleanTags(o.Tags)
	if err != nil {
		return nil, err
	}
	rows := make([]row, len(cases))
	for i, r := range cases {
		c := r.Case()
		c.Copy, c.HitCount = 0, 1 // a capture is always a first sighting
		if rows[i], err = toRow(c, tags); err != nil {
			return nil, fmt.Errorf("case %d of %d: %w", i+1, len(cases), err)
		}
	}
	if len(rows) == 0 {
		return nil, nil
	}
	saved := make([]Saved, len(rows))
	err = g.write(ctx, func(tx *sql.Tx) error {
		insert, err := tx.PrepareContext(ctx, insertCase)
		if err != nil {
			return err
		}
		defer func() { _ = insert.Close() }()
		for i, r := range rows {
			if err := r.resolve(ctx, tx); err != nil {
				return err
			}
			if o.NoDedup {
				// The next free copy number for this request. There is one
				// writer, so nothing can take it between here and the insert.
				if err := tx.QueryRowContext(ctx, `SELECT coalesce(max(copy) + 1, 0) FROM cases WHERE request_hash = ?`, r.args[0]).Scan(&r.args[1]); err != nil {
					return err
				}
			}
			var hits int
			if err := insert.QueryRowContext(ctx, r.args...).Scan(&saved[i].ID, &hits); err != nil {
				return err
			}
			saved[i].Duplicate = hits > 1
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("store: save cases: %w", err)
	}
	return saved, nil
}

// write runs fn in a write transaction.
func (g *Golden) write(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := g.db.w.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

const selectCase = `SELECT id, ` + caseColumns + `, (` + servedJSON + ` WHERE s.id = cases.served_model) FROM cases`

// scanner is the part of *sql.Row and *sql.Rows that scanCase needs.
type scanner interface{ Scan(dest ...any) error }

// tokens is a token count as a column value: NULL when the counts are
// unknown.
func tokens(u model.Usage, n int64) any {
	if u.Unknown {
		return nil
	}
	return n
}

// usageColumns scans the four token columns, which are NULL together when
// the response carried no usage.
type usageColumns [4]sql.NullInt64

func (u *usageColumns) dest() []any { return []any{&u[0], &u[1], &u[2], &u[3]} }

func (u usageColumns) into(dst *model.Usage) {
	if !u[0].Valid && !u[1].Valid {
		*dst = model.Usage{Unknown: true}
		return
	}
	dst.InputTokens, dst.OutputTokens, dst.CacheReadTokens, dst.CacheWriteTokens = u[0].Int64, u[1].Int64, u[2].Int64, u[3].Int64
}

// timingsColumn is a response's timings as a column value: NULL when the
// server reported none.
func timingsColumn(t *model.Timings) (any, error) {
	if t == nil {
		return nil, nil
	}
	b, err := jsonx.Marshal(t)
	if err != nil {
		return nil, err
	}
	return string(bytes.TrimSpace(b)), nil
}

func scanTimings(col sql.NullString) (*model.Timings, error) {
	if !col.Valid {
		return nil, nil
	}
	var t model.Timings
	if err := json.Unmarshal([]byte(col.String), &t); err != nil {
		return nil, err
	}
	return &t, nil
}

func scanCase(s scanner) (model.Case, error) {
	var (
		c                                       model.Case
		at, headers, params, request, canonical string
		response, output, tags                  string
		cost                                    sql.NullFloat64
		usage                                   usageColumns
	)
	dest := append([]any{&c.ID, &c.RequestHash, &c.Copy, &at, &c.Provider, &c.Endpoint, &c.Model, &c.PromptFP, &c.Stream,
		&headers, &params, &request, &canonical, &response, &output, &c.LatencyMs, &c.TTFBMs}, usage.dest()...)
	var timings, served sql.NullString
	var servedRow sql.NullInt64
	var egress string
	err := s.Scan(append(dest, &cost, &c.HitCount, &tags, &c.Route, &timings, &servedRow, &egress, &c.Agent, &served)...)
	if err != nil {
		return model.Case{}, err
	}
	if served.Valid {
		c.ServedModel = &model.ServedModel{}
		if err := json.Unmarshal([]byte(served.String), c.ServedModel); err != nil {
			return model.Case{}, fmt.Errorf("case %d: served identity: %w", c.ID, err)
		}
	}
	if c.Timings, err = scanTimings(timings); err != nil {
		return model.Case{}, fmt.Errorf("case %d: timings: %w", c.ID, err)
	}
	usage.into(&c.Usage)
	if c.Route == model.DefaultRoute {
		c.Route = "" // the default route is the zero value; see Case.RouteName
	}
	if egress == model.EgressLocal {
		c.Egress = model.EgressLocal // any is the zero value
	}
	if c.CapturedAt, err = parseTime(at); err != nil {
		return model.Case{}, fmt.Errorf("case %d: captured_at: %w", c.ID, err)
	}
	for column, into := range map[string]struct {
		text string
		v    any
	}{
		"headers": {headers, &c.Headers}, "params": {params, &c.Params}, "canonical": {canonical, &c.Canonical},
		"output": {output, &c.Output}, "tags": {tags, &c.Tags},
	} {
		if err := json.Unmarshal([]byte(into.text), into.v); err != nil {
			return model.Case{}, fmt.Errorf("case %d: %s: %w", c.ID, column, err)
		}
	}
	if len(c.Headers) == 0 {
		c.Headers = nil
	}
	if len(c.Params) == 0 {
		c.Params = nil
	}
	if len(c.Tags) == 0 {
		c.Tags = nil
	}
	c.Request, c.Response = json.RawMessage(request), json.RawMessage(response)
	if cost.Valid {
		c.CostUSD = &cost.Float64
	}
	return c, nil
}

// Case loads one case by id. It returns ErrNotFound if there is none.
func (g *Golden) Case(ctx context.Context, id int64) (model.Case, error) {
	c, err := scanCase(g.db.r.QueryRowContext(ctx, selectCase+` WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return model.Case{}, fmt.Errorf("case %d: %w", id, ErrNotFound)
	}
	return c, err
}
