package cli

import (
	"fmt"
	"io"
	"sort"
	"text/tabwriter"

	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/stats"
	"github.com/solasamuel/llmtap/internal/store"
)

// throughputNote explains the columns of a throughput table.
const throughputNote = "PREFILL and DECODE are tokens a second for reading the prompt and for writing the answer, as the server reported them. P50 is the median; P95 is the slowest 5% of the calls: 95% were at least this fast. CACHED is the share of prompt tokens the server took from its prompt cache."

// servedThroughput is the throughput of the cases of one model captured
// under one served identity.
type servedThroughput struct {
	Model  string             `json:"model"`
	Served *model.ServedModel `json:"served_model,omitempty"`
	stats.Throughput
}

// throughputByServed sums up the stored timings for each model and
// served identity, sorted by model and then identity. Cases without
// timings are in no row.
func throughputByServed(metrics []store.Metric) []servedThroughput {
	type key struct{ model, served string }
	timings := map[key][]model.Timings{}
	identity := map[key]*model.ServedModel{}
	var keys []key
	for _, m := range metrics {
		if m.Timings == nil {
			continue
		}
		k := key{model: m.Model}
		if m.Served != nil {
			k.served = m.Served.String()
		}
		if _, seen := timings[k]; !seen {
			keys = append(keys, k)
			identity[k] = m.Served
		}
		timings[k] = append(timings[k], *m.Timings)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].model != keys[j].model {
			return keys[i].model < keys[j].model
		}
		return keys[i].served < keys[j].served
	})
	rows := []servedThroughput{}
	for _, k := range keys {
		rows = append(rows, servedThroughput{Model: k.model, Served: identity[k], Throughput: *stats.ThroughputOf(timings[k])})
	}
	return rows
}

// rate shows tokens a second, or "-" when no call measured them.
func rate(v float64, measured int) string {
	if measured == 0 {
		return "-"
	}
	return fmt.Sprintf("%.1f", v)
}

func cacheShare(t stats.Throughput) string {
	if t.PromptTokens == 0 {
		return "-"
	}
	return fmt.Sprintf("%.0f%%", 100*t.CacheShare)
}

func throughputCells(t stats.Throughput) string {
	return fmt.Sprintf("%d\t%s\t%s\t%s\t%s\t%s", t.Timed, rate(t.PrefillP50, t.PrefillTimed), rate(t.PrefillP95, t.PrefillTimed),
		rate(t.DecodeP50, t.DecodeTimed), rate(t.DecodeP95, t.DecodeTimed), cacheShare(t))
}

// printThroughput prints the throughput table of a store. Identity text
// came from a server: it is printed defanged.
func printThroughput(w io.Writer, rows []servedThroughput) error {
	if len(rows) == 0 {
		return nil
	}
	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "MODEL\tSERVED\tTIMED\tPREFILL P50\tPREFILL P95\tDECODE P50\tDECODE P95\tCACHED")
	for _, r := range rows {
		served := "-"
		if r.Served != nil {
			served = defang(r.Served.String())
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\n", r.Model, served, throughputCells(r.Throughput))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	fmt.Fprintf(w, "\n%s\n", throughputNote)
	return nil
}

// printComparedThroughput prints captured against replayed throughput.
func printComparedThroughput(w io.Writer, c *stats.ThroughputComparison) error {
	if c == nil {
		return nil
	}
	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "THROUGHPUT\tTIMED\tPREFILL P50\tPREFILL P95\tDECODE P50\tDECODE P95\tCACHED")
	if c.Captured != nil {
		fmt.Fprintf(tw, "CAPTURED\t%s\n", throughputCells(*c.Captured))
	}
	if c.Replayed != nil {
		fmt.Fprintf(tw, "REPLAYED\t%s\n", throughputCells(*c.Replayed))
	}
	if c.PrefillRatio != nil || c.DecodeRatio != nil {
		ratio := func(r *float64) string {
			if r == nil {
				return "-"
			}
			return fmt.Sprintf("%.2fx", *r)
		}
		fmt.Fprintf(tw, "REPLAYED/CAPTURED\t\t%s\t\t%s\t\t\n", ratio(c.PrefillRatio), ratio(c.DecodeRatio))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	fmt.Fprintf(w, "\n%s\nThroughput is reported only: no exit code depends on it.\n", throughputNote)
	return nil
}
