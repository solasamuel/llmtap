package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/solasamuel/llmtap/internal/model"
)

// Filter selects cases. The zero value selects every case; each field that
// is set narrows the selection.
type Filter struct {
	Provider string    `json:"provider,omitempty"`  // adapter name, exact
	Model    string    `json:"model,omitempty"`     // exact
	PromptFP string    `json:"prompt_fp,omitempty"` // prompt fingerprint, or model.NoPrompt
	Since    time.Time `json:"since,omitzero"`      // captured at or after
	Until    time.Time `json:"until,omitzero"`      // captured before
	IDs      []int64   `json:"ids,omitempty"`
	Tag      string    `json:"tag,omitempty"` // exact
	// Text is a substring of what was said: the system prompt, the
	// messages, tool inputs and results, and the output. Letter case is
	// ignored for ASCII. JSON structure, field names and tool names are
	// not searched.
	Text string `json:"text,omitempty"`

	// Limit is the most cases to return; 0 means no limit. Offset skips
	// that many first. Cases are ordered by id.
	Limit  int `json:"limit,omitempty"`
	Offset int `json:"offset,omitempty"`
}

// IsZero reports whether the filter selects every case.
func (f Filter) IsZero() bool {
	return f.Provider == "" && f.Model == "" && f.PromptFP == "" && f.Since.IsZero() && f.Until.IsZero() &&
		f.IDs == nil && f.Tag == "" && f.Text == "" && f.Limit == 0 && f.Offset == 0
}

// said finds a substring in the string values of one JSON column that hold
// conversation content: "text" fields and everything inside a tool input.
// Tool definitions are left out; their schemas are not conversation.
func said(column string) string {
	return `EXISTS (SELECT 1 FROM json_tree(cases.` + column + `) AS j
    WHERE j.type = 'text' AND j.fullkey NOT LIKE '$.tools%'
      AND (j.key = 'text' OR j.key = 'input' OR j.fullkey LIKE '%.input.%' OR j.fullkey LIKE '%.input[%')
      AND instr(lower(j.value), lower(?)) > 0)`
}

// where compiles the filter to a WHERE clause. Every value travels as a
// bound parameter; nothing from the filter is ever part of the SQL text.
func (f Filter) where() (string, []any, error) {
	if f.Limit < 0 || f.Offset < 0 {
		return "", nil, errors.New("store: limit and offset cannot be negative")
	}
	var conds []string
	var args []any
	add := func(cond string, a ...any) {
		conds = append(conds, cond)
		args = append(args, a...)
	}
	if f.Provider != "" {
		add("provider = ?", f.Provider)
	}
	if f.Model != "" {
		add("model = ?", f.Model)
	}
	if f.PromptFP != "" {
		add("prompt_fp = ?", f.PromptFP)
	}
	if !f.Since.IsZero() {
		add("captured_at >= ?", formatTime(f.Since))
	}
	if !f.Until.IsZero() {
		add("captured_at < ?", formatTime(f.Until))
	}
	if f.IDs != nil {
		// One parameter however many ids there are.
		list, err := json.Marshal(f.IDs)
		if err != nil {
			return "", nil, err
		}
		add("id IN (SELECT value FROM json_each(?))", string(list))
	}
	if f.Tag != "" {
		add("EXISTS (SELECT 1 FROM json_each(cases.tags) WHERE value = ?)", f.Tag)
	}
	if f.Text != "" {
		add("("+said("canonical")+" OR "+said("output")+")", f.Text, f.Text)
	}
	if len(conds) == 0 {
		return "", args, nil
	}
	return " WHERE " + strings.Join(conds, " AND "), args, nil
}

// Cases returns the cases the filter selects, ordered by id.
func (g *Golden) Cases(ctx context.Context, f Filter) ([]model.Case, error) {
	where, args, err := f.where()
	if err != nil {
		return nil, err
	}
	q := selectCase + where + " ORDER BY id"
	switch {
	case f.Limit > 0:
		q += " LIMIT ? OFFSET ?"
		args = append(args, f.Limit, f.Offset)
	case f.Offset > 0:
		q += " LIMIT -1 OFFSET ?"
		args = append(args, f.Offset)
	}
	rows, err := g.db.r.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []model.Case
	for rows.Next() {
		c, err := scanCase(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Count returns how many cases the filter selects, ignoring Limit and Offset.
func (g *Golden) Count(ctx context.Context, f Filter) (int, error) {
	f.Limit, f.Offset = 0, 0
	where, args, err := f.where()
	if err != nil {
		return 0, err
	}
	var n int
	err = g.db.r.QueryRowContext(ctx, "SELECT count(*) FROM cases"+where, args...).Scan(&n)
	return n, err
}

// Prompt is one system prompt found in a store.
type Prompt struct {
	Fingerprint string   `json:"fingerprint"` // model.NoPrompt for cases without a system prompt
	Cases       int      `json:"cases"`
	Models      []string `json:"models"`  // sorted
	Preview     string   `json:"preview"` // the first 80 characters, on one line
}

// previewLen is how much of a prompt Prompts shows, in characters.
const previewLen = 80

// Prompts lists the system prompts in the store, the one with the most
// cases first.
func (g *Golden) Prompts(ctx context.Context) ([]Prompt, error) {
	rows, err := g.db.r.QueryContext(ctx, `
SELECT p.prompt_fp, p.n, first.canonical,
       (SELECT json_group_array(model) FROM (SELECT DISTINCT model FROM cases WHERE prompt_fp = p.prompt_fp ORDER BY model))
FROM (SELECT prompt_fp, count(*) AS n, min(id) AS first_id FROM cases GROUP BY prompt_fp) AS p
JOIN cases AS first ON first.id = p.first_id
ORDER BY p.n DESC, p.prompt_fp`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Prompt
	for rows.Next() {
		var p Prompt
		var canonical, models string
		if err := rows.Scan(&p.Fingerprint, &p.Cases, &canonical, &models); err != nil {
			return nil, err
		}
		var conv model.Conversation
		if err := json.Unmarshal([]byte(canonical), &conv); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(models), &p.Models); err != nil {
			return nil, err
		}
		p.Preview = Preview(conv.SystemText(), previewLen)
		out = append(out, p)
	}
	return out, rows.Err()
}

// Preview puts text on one line and cuts it to at most n characters.
func Preview(text string, n int) string {
	flat := strings.Join(strings.Fields(text), " ")
	if r := []rune(flat); len(r) > n {
		return string(r[:n])
	}
	return flat
}
