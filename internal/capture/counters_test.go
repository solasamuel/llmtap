package capture

import (
	"strings"
	"sync"
	"testing"
)

func TestCountersZeroValueIsReady(t *testing.T) {
	var c Counters
	s := c.Snapshot()
	if s.Captured != 0 || s.TotalSkipped() != 0 || s.TotalErrors() != 0 {
		t.Fatalf("snapshot = %+v", s)
	}
}

func TestEachSkipReasonAndStageIsCountedSeparately(t *testing.T) {
	var c Counters
	for _, r := range SkipReasons() {
		c.Skipped(r)
	}
	for _, st := range Stages() {
		c.Error(st)
	}
	s := c.Snapshot()
	if len(SkipReasons()) != 10 {
		t.Fatalf("want the 7 skip reasons from AC2.5.3, the capture filter's (AC11.7.2), the unmatched path's (AC14.1.2) and the refused connection's (AC14.7.4), got %v", SkipReasons())
	}
	for _, r := range SkipReasons() {
		if s.Skipped[r] != 1 {
			t.Errorf("skipped[%s] = %d, want 1", r, s.Skipped[r])
		}
	}
	for _, st := range Stages() {
		if s.Errors[st] != 1 {
			t.Errorf("errors[%s] = %d, want 1", st, s.Errors[st])
		}
	}
}

func TestCountersAreSafeForConcurrentUse(t *testing.T) {
	var c Counters
	var wg sync.WaitGroup
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				c.Captured()
				c.Dropped()
				c.Skipped(SkipStatus)
			}
		}()
	}
	wg.Wait()
	s := c.Snapshot()
	if s.Captured != 5000 || s.Dropped != 5000 || s.Skipped[SkipStatus] != 5000 {
		t.Fatalf("snapshot = %+v", s)
	}
}

// AC1.3.3: the summary reports captured, deduplicated, dropped, skipped by reason, errors.
func TestSummary(t *testing.T) {
	var c Counters
	for range 5 {
		c.Captured()
	}
	c.Deduplicated()
	c.Deduplicated()
	c.Skipped(SkipStatus)
	c.Skipped(SkipStatus)
	c.Skipped(SkipEndpoint)
	c.Error(StageRedact)

	got := c.Snapshot().String()
	want := strings.Join([]string{
		"capture summary",
		"  captured      5",
		"  deduplicated  2",
		"  dropped       0",
		"  skipped       3 (status 2, endpoint 1)",
		"  errors        1 (redact 1)",
		"",
	}, "\n")
	if got != want {
		t.Fatalf("summary:\n%s\nwant:\n%s", got, want)
	}
}

func TestSummaryWithNothingCaptured(t *testing.T) {
	var c Counters
	got := c.Snapshot().String()
	if !strings.Contains(got, "  skipped       0\n") || !strings.Contains(got, "  errors        0\n") {
		t.Fatalf("summary:\n%s", got)
	}
}
