package capture

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"path"
)

// Filter limits what a record session stores. An agent session sends
// hundreds of requests that differ by one turn; a filter keeps the store
// to the ones worth replaying. Everything is still proxied.
type Filter struct {
	// Models are the models to keep: exact ids, or patterns with * as in
	// a file name ("claude-opus-*"). Empty keeps every model.
	Models []string
	// Rate is the share of requests to keep, above 0 and up to 1. Zero
	// means all of them.
	Rate float64
}

// Validate reports a filter that cannot be applied.
func (f Filter) Validate() error {
	for _, m := range f.Models {
		if _, err := path.Match(m, ""); err != nil || m == "" {
			return fmt.Errorf("%q is not a model id or pattern", m)
		}
	}
	if f.Rate < 0 || f.Rate > 1 {
		return fmt.Errorf("a rate of %v is not between 0 and 1", f.Rate)
	}
	return nil
}

func (f Filter) wantsModel(name string) bool {
	if len(f.Models) == 0 {
		return true
	}
	for _, m := range f.Models {
		if ok, _ := path.Match(m, name); ok {
			return true
		}
	}
	return false
}

// sampled decides from the request's own bytes, so the same request is
// always kept or always dropped: a retry does not get a second draw, and
// with deduplication on a repeated request counts hits on one case.
func (f Filter) sampled(request []byte) bool {
	if f.Rate <= 0 || f.Rate >= 1 {
		return true
	}
	sum := sha256.Sum256(request)
	return float64(binary.BigEndian.Uint64(sum[:8])>>11)/(1<<53) < f.Rate
}

// Filtered passes on the exchanges the filter keeps and skips the rest.
// It runs after normalisation, which is what knows the model.
func Filtered(f Filter, next Handler) Handler {
	if len(f.Models) == 0 && (f.Rate <= 0 || f.Rate >= 1) {
		return next
	}
	return func(ctx context.Context, ex *Exchange) error {
		if ex.Case == nil || !f.wantsModel(ex.Case.Model) || !f.sampled(ex.RequestBody) {
			return Skip(SkipFiltered)
		}
		return next(ctx, ex)
	}
}
