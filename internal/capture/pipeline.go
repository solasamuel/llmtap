package capture

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
)

// Handler processes one captured exchange off the request path. Its result
// decides which counter moves:
//
//	nil            captured
//	ErrDuplicate   deduplicated
//	Skip(reason)   skipped[reason]
//	StageErr(s, …) errors[s]
//	anything else  errors[unknown]
type Handler func(ctx context.Context, ex *Exchange) error

// ErrDuplicate reports that an identical case is already stored.
var ErrDuplicate = errors.New("duplicate case")

// SkipError says an exchange was deliberately not captured.
type SkipError struct{ Reason SkipReason }

func (e *SkipError) Error() string { return "skipped: " + e.Reason.String() }

// Skip returns a SkipError.
func Skip(r SkipReason) error { return &SkipError{Reason: r} }

// StageError is a failure in one step of the capture path.
type StageError struct {
	Stage Stage
	Err   error
}

func (e *StageError) Error() string { return e.Stage.String() + ": " + e.Err.Error() }
func (e *StageError) Unwrap() error { return e.Err }

// StageErr wraps err with the stage it happened in.
func StageErr(s Stage, err error) error { return &StageError{Stage: s, Err: err} }

// Pipeline moves capture work off the request path. The proxy hands over
// completed exchanges with TryEnqueue, which never blocks; workers run the
// Handler. When the queue is full the exchange is dropped and counted:
// losing a capture is cheap, slowing the application is not.
type Pipeline struct {
	handler  Handler
	counters *Counters
	log      *slog.Logger

	mu     sync.RWMutex // guards closed and sends on queue against close(queue)
	closed bool
	queue  chan *Exchange

	wg     sync.WaitGroup
	ctx    context.Context // cancelled when a drain deadline passes
	cancel context.CancelFunc
}

// NewPipeline starts workers goroutines consuming a queue of the given size.
func NewPipeline(size, workers int, h Handler, c *Counters, log *slog.Logger) *Pipeline {
	ctx, cancel := context.WithCancel(context.Background())
	p := &Pipeline{handler: h, counters: c, log: log, queue: make(chan *Exchange, size), ctx: ctx, cancel: cancel}
	for range max(workers, 1) {
		p.wg.Add(1)
		go p.work()
	}
	return p
}

// TryEnqueue queues ex for processing and reports whether it was accepted.
// It never blocks. A refused exchange is counted as dropped.
func (p *Pipeline) TryEnqueue(ex *Exchange) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if !p.closed {
		select {
		case p.queue <- ex:
			return true
		default:
		}
	}
	p.counters.Dropped()
	if n := p.counters.dropped.Load(); n == 1 || n%1000 == 0 {
		p.log.Warn("capture queue full or closed: exchanges are being dropped, the proxy is unaffected", "dropped", n)
	}
	return false
}

// Close stops accepting exchanges and waits for queued ones to finish, or
// for ctx to end. On a missed deadline it cancels the handlers' context and
// returns an error saying how much work was abandoned.
func (p *Pipeline) Close(ctx context.Context) error {
	p.mu.Lock()
	if !p.closed {
		p.closed = true
		close(p.queue)
	}
	p.mu.Unlock()

	drained := make(chan struct{})
	go func() { p.wg.Wait(); close(drained) }()
	select {
	case <-drained:
		p.cancel()
		return nil
	case <-ctx.Done():
		left := len(p.queue)
		p.cancel()
		return fmt.Errorf("capture queue did not drain in time: %d queued exchanges abandoned, plus any in progress", left)
	}
}

func (p *Pipeline) work() {
	defer p.wg.Done()
	for ex := range p.queue {
		p.handle(ex)
	}
}

func (p *Pipeline) handle(ex *Exchange) {
	defer func() {
		if r := recover(); r != nil {
			p.counters.Error(StagePanic)
			// The panic value may quote request data, so only its type is logged.
			p.log.Error("panic in capture path; the exchange was discarded", "panic_type", fmt.Sprintf("%T", r), "stack", string(debug.Stack()))
		}
	}()
	err := p.handler(p.ctx, ex)
	var skip *SkipError
	var stage *StageError
	switch {
	case err == nil:
		p.counters.Captured()
	case errors.Is(err, ErrDuplicate):
		p.counters.Deduplicated()
	case errors.As(err, &skip):
		p.counters.Skipped(skip.Reason)
	case errors.As(err, &stage):
		p.counters.Error(stage.Stage)
		p.log.Warn("capture failed; the exchange was discarded", "stage", stage.Stage.String(), "path", ex.Path)
	default:
		p.counters.Error(StageUnknown)
		p.log.Warn("capture failed; the exchange was discarded", "stage", StageUnknown.String(), "path", ex.Path)
	}
}
