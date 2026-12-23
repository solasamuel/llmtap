// Package capture holds the off-request-path capture pipeline. This file
// defines the counters that explain what the proxy did and did not capture.
package capture

import (
	"fmt"
	"strings"
	"sync/atomic"
)

// SkipReason says why an exchange was proxied but not stored.
type SkipReason int

const (
	SkipStatus        SkipReason = iota // response was not 2xx
	SkipEndpoint                        // not a generation endpoint
	SkipAborted                         // client disconnected mid-response
	SkipOversized                       // body exceeded the capture cap
	SkipUndecodable                     // content encoding could not be decoded
	SkipIncomplete                      // stream ended without its terminal event
	SkipUnsupported                     // adapter does not support the request
	SkipFiltered                        // left out by the session's capture filter
	SkipNoRoute                         // no route matched the path; refused, not forwarded
	SkipEgressRefused                   // the upstream's address is not local and egress is local-only; not forwarded
	numSkipReasons
)

var skipNames = [numSkipReasons]string{"status", "endpoint", "aborted", "oversized", "undecodable", "incomplete", "unsupported", "filter", "no_route", "egress_refused"}

func (r SkipReason) String() string { return skipNames[r] }

// SkipReasons lists every skip reason in display order.
func SkipReasons() []SkipReason {
	out := make([]SkipReason, numSkipReasons)
	for i := range out {
		out[i] = SkipReason(i)
	}
	return out
}

// Stage names the capture step in which an error occurred.
type Stage int

const (
	StageDecode Stage = iota
	StageReassemble
	StageNormalise
	StageRedact
	StageStore
	StagePanic
	StageUnknown // a handler returned an error it did not classify
	numStages
)

var stageNames = [numStages]string{"decode", "reassemble", "normalise", "redact", "store", "panic", "unknown"}

func (s Stage) String() string { return stageNames[s] }

// Stages lists every stage in pipeline order.
func Stages() []Stage {
	out := make([]Stage, numStages)
	for i := range out {
		out[i] = Stage(i)
	}
	return out
}

// Counters tallies capture outcomes. The zero value is ready to use and all
// methods are safe for concurrent use.
type Counters struct {
	captured, deduplicated, dropped atomic.Int64
	invalidAgents                   atomic.Int64
	skipped                         [numSkipReasons]atomic.Int64
	errors                          [numStages]atomic.Int64
}

func (c *Counters) Captured()     { c.captured.Add(1) }
func (c *Counters) Deduplicated() { c.deduplicated.Add(1) }
func (c *Counters) Dropped()      { c.dropped.Add(1) }

// InvalidAgent counts a request whose agent header was not a label, or
// looked like a secret: it was handled as a request without one.
func (c *Counters) InvalidAgent() { c.invalidAgents.Add(1) }

func (c *Counters) Skipped(r SkipReason) { c.skipped[r].Add(1) }
func (c *Counters) Error(s Stage)        { c.errors[s].Add(1) }

// Snapshot is a point-in-time copy of the counters.
type Snapshot struct {
	Captured     int64
	Deduplicated int64
	Dropped      int64 // queue was full
	// InvalidAgents are requests whose agent header was refused.
	InvalidAgents int64
	Skipped       map[SkipReason]int64
	Errors        map[Stage]int64
}

// Snapshot copies the current values.
func (c *Counters) Snapshot() Snapshot {
	s := Snapshot{
		Captured:      c.captured.Load(),
		Deduplicated:  c.deduplicated.Load(),
		Dropped:       c.dropped.Load(),
		InvalidAgents: c.invalidAgents.Load(),
		Skipped:       make(map[SkipReason]int64, numSkipReasons),
		Errors:        make(map[Stage]int64, numStages),
	}
	for _, r := range SkipReasons() {
		s.Skipped[r] = c.skipped[r].Load()
	}
	for _, st := range Stages() {
		s.Errors[st] = c.errors[st].Load()
	}
	return s
}

func (s Snapshot) TotalSkipped() (n int64) {
	for _, v := range s.Skipped {
		n += v
	}
	return n
}

func (s Snapshot) TotalErrors() (n int64) {
	for _, v := range s.Errors {
		n += v
	}
	return n
}

// String renders the summary printed when record exits.
func (s Snapshot) String() string {
	var skipped, errs []string
	for _, r := range SkipReasons() {
		if n := s.Skipped[r]; n > 0 {
			skipped = append(skipped, fmt.Sprintf("%s %d", r, n))
		}
	}
	for _, st := range Stages() {
		if n := s.Errors[st]; n > 0 {
			errs = append(errs, fmt.Sprintf("%s %d", st, n))
		}
	}
	var b strings.Builder
	b.WriteString("capture summary\n")
	fmt.Fprintf(&b, "  captured      %d\n", s.Captured)
	fmt.Fprintf(&b, "  deduplicated  %d\n", s.Deduplicated)
	fmt.Fprintf(&b, "  dropped       %d\n", s.Dropped)
	fmt.Fprintf(&b, "  skipped       %d%s\n", s.TotalSkipped(), detail(skipped))
	fmt.Fprintf(&b, "  errors        %d%s\n", s.TotalErrors(), detail(errs))
	if s.InvalidAgents > 0 {
		fmt.Fprintf(&b, "  agent labels  %d invalid: not a label of at most 64 letters, digits, '.', '_' and '-', or shaped like a secret; stored without an agent\n", s.InvalidAgents)
	}
	return b.String()
}

func detail(parts []string) string {
	if len(parts) == 0 {
		return ""
	}
	return " (" + strings.Join(parts, ", ") + ")"
}
