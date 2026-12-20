package store

import (
	"context"
	"database/sql"

	"github.com/solasamuel/llmtap/internal/model"
)

// Metric is the cost and latency figures of one case, without its bodies.
type Metric struct {
	ID        int64
	Model     string
	Stream    bool
	LatencyMs int64
	TTFBMs    int64
	Usage     model.Usage
	CostUSD   *float64 // nil: no cost was stored with the case
}

// Metrics returns the figures of the cases the filter selects, ordered by
// id. It reads no request or response, so it stays cheap on a store whose
// cases are large.
func (g *Golden) Metrics(ctx context.Context, f Filter) ([]Metric, error) {
	where, args, err := f.where()
	if err != nil {
		return nil, err
	}
	rows, err := g.db.r.QueryContext(ctx, `SELECT id, model, stream, latency_ms, ttfb_ms,
  input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, cost_usd FROM cases`+where+" ORDER BY id", args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Metric
	for rows.Next() {
		var (
			m    Metric
			cost sql.NullFloat64
		)
		if err := rows.Scan(&m.ID, &m.Model, &m.Stream, &m.LatencyMs, &m.TTFBMs,
			&m.Usage.InputTokens, &m.Usage.OutputTokens, &m.Usage.CacheReadTokens, &m.Usage.CacheWriteTokens, &cost); err != nil {
			return nil, err
		}
		if cost.Valid {
			m.CostUSD = &cost.Float64
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
