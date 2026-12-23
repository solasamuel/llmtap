package probe

import (
	"context"
	"sync"

	"github.com/solasamuel/llmtap/internal/model"
)

// Watcher keeps the identity of one server up to date without asking on
// every exchange: it reads once, and again only when a reply shows a
// model or build other than the last one seen. Its methods are for the
// capture worker and for replay; neither is on a client's request path.
type Watcher struct {
	read func(context.Context) (model.ServedModel, error)

	mu       sync.Mutex
	identity *model.ServedModel // nil: unknown
	seen     bool               // a reply has been seen since the last reading
	model    string             // of the last reply
	build    string
}

// NewWatcher returns a watcher that reads the identity with read.
func NewWatcher(read func(context.Context) (model.ServedModel, error)) *Watcher {
	return &Watcher{read: read}
}

func (w *Watcher) refresh(ctx context.Context) {
	w.seen = false
	id, err := w.read(ctx)
	if err != nil {
		w.identity = nil
		return
	}
	w.identity = &id
}

// Start reads the identity if it is not known yet.
func (w *Watcher) Start(ctx context.Context) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.identity == nil {
		w.refresh(ctx)
	}
}

// Seen is told the model and build a reply carried, and returns the
// identity the reply was served under, or nil when it cannot be read.
func (w *Watcher) Seen(ctx context.Context, replyModel, build string) *model.ServedModel {
	w.mu.Lock()
	defer w.mu.Unlock()
	switch {
	case w.identity == nil:
		w.refresh(ctx)
	case w.seen && (replyModel != w.model || build != w.build):
		w.refresh(ctx)
	case !w.seen && build != "" && w.identity.Build != "" && build != w.identity.Build:
		// The first reply since the reading already comes from another build.
		w.refresh(ctx)
	}
	w.seen, w.model, w.build = true, replyModel, build
	return w.current()
}

// Current is the identity as last read, or nil.
func (w *Watcher) Current() *model.ServedModel {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.current()
}

func (w *Watcher) current() *model.ServedModel {
	if w.identity == nil {
		return nil
	}
	id := *w.identity
	return &id
}
