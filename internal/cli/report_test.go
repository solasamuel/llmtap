package cli

import (
	"strings"
	"testing"

	"github.com/solasamuel/llmtap/internal/exit"
)

func (r *replayRig) report(args ...string) (code int, stdout, stderr string) {
	r.t.Helper()
	return run(r.t, envOf(r.env), append([]string{"report", "--store", r.store, "--state-dir", r.state}, args...)...)
}

// TC-100: the report of a past run is rendered again from the stores
// alone, the same as it was printed, and sends nothing (AC6.5.3).
func TestReportReRendersARun(t *testing.T) {
	r := newReplayRig(t)
	r.scriptJudge("Where is my parcel?")
	_, first, _ := r.run("--model", "claude-opus-5-5", "--judge", "--filter", "provider=anthropic")
	run, _ := r.last()
	sent := len(r.up.Requests())

	for _, args := range [][]string{{run.ID}, {}} { // no id: the latest run
		_, again, stderr := r.report(args...)
		if again != first {
			t.Errorf("report %v differs from what replay printed.\n--- replay\n%s\n--- report\n%s\n%s", args, first, again, stderr)
		}
	}
	if got := len(r.up.Requests()); got != sent {
		t.Errorf("report sent %d requests", got-sent)
	}
	for _, want := range []string{"took ", "Regressed:", "case 1", "score 0.15"} {
		if !strings.Contains(first, want) {
			t.Errorf("report lacks %q:\n%s", want, first)
		}
	}
	if strings.Contains(first, "\x1b") {
		t.Error("escape sequences in output that is not a terminal")
	}

	// --verbose quotes the two answers under a regression.
	_, verbose, _ := r.report(run.ID, "--verbose")
	for _, want := range []string{"original: ", "new:      A new answer."} {
		if !strings.Contains(verbose, want) {
			t.Errorf("verbose report lacks %q:\n%s", want, verbose)
		}
	}
	if strings.Contains(first, "new:      ") {
		t.Error("answers quoted without --verbose")
	}
	if _, v, _ := r.run("--model", "claude-opus-5-5", "--judge", "--ids", "1", "--verbose"); !strings.Contains(v, "new:      A new answer.") {
		t.Errorf("replay --verbose does not quote the answers:\n%s", v)
	}
}

func TestReportUsageErrors(t *testing.T) {
	r := newReplayRig(t)
	if code, _, stderr := r.report(); code != exit.Usage || !strings.Contains(stderr, "no runs") {
		t.Errorf("no run store: exit %d\n%s", code, stderr)
	}
	r.up.Respond(nil)
	r.run("--baseline", "--ids", "1")
	if code, _, stderr := r.report("20200101-000000-ffffff"); code != exit.Usage || !strings.Contains(stderr, "llmtap runs") {
		t.Errorf("unknown run: exit %d\n%s", code, stderr)
	}
	if code, _, _ := r.report("a", "b"); code != exit.Usage {
		t.Errorf("two ids: exit %d", code)
	}
	// An unjudged run still has a report, and it says what it is not.
	code, stdout, _ := r.report()
	if code != exit.OK || !strings.Contains(stdout, "Not judged") {
		t.Errorf("unjudged run: exit %d\n%s", code, stdout)
	}
}
