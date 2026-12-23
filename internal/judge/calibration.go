package judge

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sync"

	"github.com/solasamuel/llmtap/internal/model"
)

//go:embed calibration.jsonl
var calibration []byte

// Pair is a labelled comparison: two answers to one request, and what a
// careful reader makes of them.
type Pair struct {
	ID       string `json:"id"`
	Label    string `json:"label"` // equivalent, improved or regressed
	System   string `json:"system,omitempty"`
	User     string `json:"user"`
	Original string `json:"original"`
	New      string `json:"new"`
	Why      string `json:"why"` // the reason for the label, for people
}

// Calibration is the set of labelled pairs that ships with llmtap. It is
// small and plain on purpose: it shows whether a judge can be trusted
// with the obvious, not how it does on a team's own traffic.
func Calibration() []Pair {
	var pairs []Pair
	sc := bufio.NewScanner(bytes.NewReader(calibration))
	for sc.Scan() {
		if len(bytes.TrimSpace(sc.Bytes())) == 0 {
			continue
		}
		var p Pair
		if err := json.Unmarshal(sc.Bytes(), &p); err != nil {
			panic(fmt.Sprintf("judge: calibration.jsonl line %d: %v", len(pairs)+1, err))
		}
		pairs = append(pairs, p)
	}
	return pairs
}

// CalibrationSHA256 identifies the labelled pairs that ship with this
// llmtap, so that a record of a judge-check says what it was measured on.
func CalibrationSHA256() string {
	sum := sha256.Sum256(calibration)
	return hex.EncodeToString(sum[:])
}

// Input is the comparison a pair stands for.
func (p Pair) Input() Input {
	block := func(s string) []model.Block { return []model.Block{{Type: model.BlockText, Text: s}} }
	in := Input{
		Request:  model.Conversation{Messages: []model.Message{{Role: model.RoleUser, Content: block(p.User)}}},
		Original: model.Output{Blocks: block(p.Original), StopReason: model.StopEndTurn},
		New:      model.Output{Blocks: block(p.New), StopReason: model.StopEndTurn},
	}
	if p.System != "" {
		in.Request.System = block(p.System)
	}
	return in
}

// Checked is one pair with what the judge made of it.
type Checked struct {
	Pair   Pair
	Result Result
}

// Report is how a judge did on a set of labelled pairs.
type Report struct {
	Pairs  int
	Agreed int
	// Disagreed are the pairs where the judge and the label differ on the
	// one question that gates a release: is this a regression?
	Disagreed []Checked
	Errors    int
	Failed    []Checked // pairs with no verdict
	Calls     int
	CostUSD   float64
	CostKnown bool
}

// Check runs the judge over labelled pairs, a few at a time, and counts
// how often it agrees with the labels. Agreement is on whether a pair is
// a regression: telling "improved" from "equivalent" is a matter of
// taste, and nothing depends on it.
func (j *Judge) Check(ctx context.Context, pairs []Pair, parallel int) (Report, error) {
	results := make([]Result, len(pairs))
	errs := make([]error, len(pairs))
	slots := make(chan struct{}, max(parallel, 1))
	var wg sync.WaitGroup
	for i, p := range pairs {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			results[i], errs[i] = j.Compare(ctx, p.Input())
		})
	}
	wg.Wait()

	report := Report{Pairs: len(pairs), CostKnown: true}
	for i, p := range pairs {
		if errs[i] != nil {
			return Report{}, errs[i]
		}
		res := results[i]
		report.Calls += res.Calls
		report.CostUSD += res.CostUSD
		report.CostKnown = report.CostKnown && res.CostKnown
		switch {
		case res.Status != StatusOK:
			report.Errors++
			report.Failed = append(report.Failed, Checked{p, res})
		case (res.Outcome == Regressed) == (p.Label == Regressed):
			report.Agreed++
		default:
			report.Disagreed = append(report.Disagreed, Checked{p, res})
		}
	}
	if !report.CostKnown {
		report.CostUSD = 0
	}
	return report, nil
}
