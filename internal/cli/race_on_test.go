//go:build race

package cli

// raceEnabled says the race detector is on: timings are several times
// slower and the latency budgets are loosened to match.
const raceEnabled = true
