package cli

import (
	"strings"
	"testing"
	"time"

	"github.com/solasamuel/llmtap/internal/exit"
	"github.com/solasamuel/llmtap/internal/pricing"
)

// TC-175 at the command line: a replay priced from a table that was
// checked more than 90 days ago says so.
func TestStalePriceTableWarns(t *testing.T) {
	checked, _ := time.Parse("2006-01-02", pricing.AsOf)
	defer func(was func() time.Time) { pricing.Now = was }(pricing.Now)

	pricing.Now = func() time.Time { return checked.AddDate(0, 0, 120) }
	r := newReplayRig(t)
	code, stdout, stderr := r.run("--baseline", "--dry-run")
	if code != exit.OK || !strings.Contains(stdout, "checked on "+pricing.AsOf) || !strings.Contains(stdout, "pricing:") {
		t.Errorf("dry run: exit %d\n%s\n%s", code, stdout, stderr)
	}
	code, stdout, stderr = r.run("--baseline")
	if code != exit.OK || !strings.Contains(stdout, "Warning: the price table was checked on "+pricing.AsOf) {
		t.Errorf("replay: exit %d\n%s\n%s", code, stdout, stderr)
	}

	pricing.Now = func() time.Time { return checked.AddDate(0, 0, 30) }
	r = newReplayRig(t)
	if _, stdout, _ := r.run("--baseline"); strings.Contains(stdout, "price table was checked") {
		t.Errorf("a warning for a fresh table:\n%s", stdout)
	}
}
