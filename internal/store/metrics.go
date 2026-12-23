package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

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
	Route     string   // the route it came through; "default" without a route table
	// Timings are what the server reported about its speed, and Served
	// the model it was serving; nil when the case has none.
	Timings *model.Timings
	Served  *model.ServedModel
	Agent   string // the agent label, or ""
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
  input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, cost_usd, route, timings,
  (`+servedJSON+` WHERE s.id = cases.served_model), agent FROM cases`+where+" ORDER BY id", args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Metric
	for rows.Next() {
		var (
			m               Metric
			cost            sql.NullFloat64
			usage           usageColumns
			timings, served sql.NullString
		)
		if err := rows.Scan(append(append([]any{&m.ID, &m.Model, &m.Stream, &m.LatencyMs, &m.TTFBMs}, usage.dest()...), &cost, &m.Route, &timings, &served, &m.Agent)...); err != nil {
			return nil, err
		}
		if m.Timings, err = scanTimings(timings); err != nil {
			return nil, fmt.Errorf("case %d: timings: %w", m.ID, err)
		}
		if served.Valid {
			m.Served = &model.ServedModel{}
			if err := json.Unmarshal([]byte(served.String), m.Served); err != nil {
				return nil, fmt.Errorf("case %d: served model: %w", m.ID, err)
			}
		}
		usage.into(&m.Usage)
		if cost.Valid {
			m.CostUSD = &cost.Float64
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
