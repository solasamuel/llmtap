package proxy

import (
	"io"
	"sync"
)

// teeBody wraps a request or response body and keeps a copy of the bytes
// that pass through it, up to a cap. It never reads ahead: the caller sees
// each byte exactly when the underlying body produces it, which is what
// keeps a token stream a stream.
//
// The copy is handed to done once, on Close. net/http closes a body only
// after it has been relayed in full, so done runs after the client already
// has every byte.
type teeBody struct {
	rc    io.ReadCloser
	limit int64
	done  func(body []byte, complete, oversized bool)

	mu     sync.Mutex
	buf    []byte
	over   bool
	sawEOF bool
	once   sync.Once
}

func newTeeBody(rc io.ReadCloser, limit int64, done func(body []byte, complete, oversized bool)) *teeBody {
	return &teeBody{rc: rc, limit: limit, done: done}
}

func (t *teeBody) Read(p []byte) (int, error) {
	n, err := t.rc.Read(p)
	t.mu.Lock()
	if n > 0 && !t.over {
		if int64(len(t.buf)+n) > t.limit {
			t.over = true
			t.buf = nil // past the cap the copy is useless; free it now
		} else {
			t.buf = append(t.buf, p[:n]...)
		}
	}
	if err == io.EOF {
		t.sawEOF = true
	}
	t.mu.Unlock()
	return n, err
}

// Close closes the underlying body and reports the copy. The body is
// complete only if it was read to EOF: a body closed early (the client went
// away) or one whose read failed is not.
func (t *teeBody) Close() error {
	err := t.rc.Close()
	t.once.Do(func() {
		if t.done == nil {
			return
		}
		t.mu.Lock()
		body, complete, over := t.buf, t.sawEOF, t.over
		t.mu.Unlock()
		t.done(body, complete, over)
	})
	return err
}

// snapshot returns what has been copied so far.
func (t *teeBody) snapshot() (body []byte, oversized bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.buf, t.over
}
