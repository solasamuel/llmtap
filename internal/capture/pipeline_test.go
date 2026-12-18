package capture

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"
)

var quiet = slog.New(slog.DiscardHandler)

func within(t *testing.T, d time.Duration, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { fn(); close(done) }()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s did not finish within %v", what, d)
	}
}

// TC-024: a full queue drops and counts; enqueueing never blocks (AC2.3.2).
func TestFullQueueDropsWithoutBlocking(t *testing.T) {
	var c Counters
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	p := NewPipeline(2, 1, func(context.Context, *Exchange) error {
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		return nil
	}, &c, quiet)

	if !p.TryEnqueue(&Exchange{}) {
		t.Fatal("first enqueue refused")
	}
	<-started // the worker now holds one exchange; the queue is empty
	for i := range 2 {
		if !p.TryEnqueue(&Exchange{}) {
			t.Fatalf("enqueue %d refused with room in the queue", i)
		}
	}
	within(t, time.Second, "enqueueing into a full queue", func() {
		for range 10 {
			if p.TryEnqueue(&Exchange{}) {
				t.Error("enqueue accepted into a full queue")
			}
		}
	})
	if n := c.Snapshot().Dropped; n != 10 {
		t.Fatalf("dropped = %d, want 10", n)
	}
	close(release)
	if err := p.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := c.Snapshot().Captured; n != 3 {
		t.Fatalf("captured = %d, want the 3 accepted exchanges", n)
	}
}

// TC-026: a panic in the capture path is contained and counted (AC2.3.4).
func TestPanicInHandlerIsContained(t *testing.T) {
	var c Counters
	var calls atomic.Int32
	p := NewPipeline(8, 1, func(context.Context, *Exchange) error {
		if calls.Add(1) == 1 {
			panic("adapter exploded")
		}
		return nil
	}, &c, quiet)
	p.TryEnqueue(&Exchange{})
	p.TryEnqueue(&Exchange{})
	if err := p.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	s := c.Snapshot()
	if s.Errors[StagePanic] != 1 || s.Captured != 1 {
		t.Fatalf("errors[panic] = %d, captured = %d; want 1 and 1 (the worker must survive)", s.Errors[StagePanic], s.Captured)
	}
}

func TestHandlerResultsAreCounted(t *testing.T) {
	var c Counters
	results := []error{
		nil,
		Skip(SkipIncomplete),
		StageErr(StageRedact, errors.New("bad rule")),
		ErrDuplicate,
		errors.New("unclassified"),
	}
	var i atomic.Int32
	p := NewPipeline(8, 1, func(context.Context, *Exchange) error { return results[i.Add(1)-1] }, &c, quiet)
	for range results {
		p.TryEnqueue(&Exchange{})
	}
	if err := p.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	s := c.Snapshot()
	if s.Captured != 1 || s.Skipped[SkipIncomplete] != 1 || s.Errors[StageRedact] != 1 || s.Deduplicated != 1 || s.Errors[StageUnknown] != 1 {
		t.Fatalf("snapshot = %+v", s)
	}
}

// AC2.3.3: Close lets queued work finish.
func TestCloseDrainsTheQueue(t *testing.T) {
	var c Counters
	p := NewPipeline(64, 2, func(context.Context, *Exchange) error {
		time.Sleep(2 * time.Millisecond)
		return nil
	}, &c, quiet)
	for range 50 {
		if !p.TryEnqueue(&Exchange{}) {
			t.Fatal("enqueue refused")
		}
	}
	if err := p.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := c.Snapshot().Captured; n != 50 {
		t.Fatalf("captured = %d, want 50", n)
	}
	if p.TryEnqueue(&Exchange{}) {
		t.Fatal("enqueue accepted after Close")
	}
	if n := c.Snapshot().Dropped; n != 1 {
		t.Fatalf("dropped = %d, want the late exchange counted", n)
	}
	if err := p.Close(context.Background()); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestCloseGivesUpAtTheDeadline(t *testing.T) {
	var c Counters
	stuck := make(chan struct{})
	defer close(stuck)
	p := NewPipeline(8, 1, func(ctx context.Context, _ *Exchange) error {
		select {
		case <-stuck:
		case <-ctx.Done(): // handlers are told when the drain deadline passes
		}
		return ctx.Err()
	}, &c, quiet)
	for range 4 {
		p.TryEnqueue(&Exchange{})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	var err error
	within(t, 2*time.Second, "Close", func() { err = p.Close(ctx) })
	if err == nil {
		t.Fatal("Close must report that the queue did not drain")
	}
}
