package proxy

import (
	"bytes"
	"errors"
	"io"
	"math/rand"
	"testing"
	"testing/iotest"
)

type closeTracker struct {
	io.Reader
	closed int
}

func (c *closeTracker) Close() error { c.closed++; return nil }

// TC-020: whatever the read pattern, the caller gets the source bytes and
// the tee holds an identical copy (AC2.2.2).
func TestTeeBodyDeliversAndCapturesTheSameBytes(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	for i := range 200 {
		src := make([]byte, rng.Intn(64*1024))
		rng.Read(src)
		var r io.Reader = bytes.NewReader(src)
		switch i % 4 {
		case 1:
			r = iotest.OneByteReader(r)
		case 2:
			r = iotest.HalfReader(r)
		case 3:
			r = iotest.DataErrReader(r) // final bytes arrive together with io.EOF
		}
		under := &closeTracker{Reader: r}
		calls := 0
		var gotCopy []byte
		var gotComplete, gotOver bool
		tee := newTeeBody(under, 1<<20, func(b []byte, complete, oversized bool) {
			calls++
			gotCopy, gotComplete, gotOver = b, complete, oversized
		})

		var delivered bytes.Buffer
		buf := make([]byte, 1+rng.Intn(8192))
		for {
			n, err := tee.Read(buf[:1+rng.Intn(len(buf))])
			delivered.Write(buf[:n])
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		if calls != 0 {
			t.Fatal("the copy must be handed over on Close, after the caller has everything")
		}
		_ = tee.Close()
		_ = tee.Close()
		if !bytes.Equal(delivered.Bytes(), src) {
			t.Fatalf("case %d: caller received different bytes", i)
		}
		if !bytes.Equal(gotCopy, src) || !gotComplete || gotOver {
			t.Fatalf("case %d: copy equal=%v complete=%v oversized=%v", i, bytes.Equal(gotCopy, src), gotComplete, gotOver)
		}
		if calls != 1 || under.closed == 0 {
			t.Fatalf("case %d: done called %d times, underlying closed %d times", i, calls, under.closed)
		}
	}
}

func TestTeeBodyOverCapStopsCopyingButKeepsDelivering(t *testing.T) {
	src := bytes.Repeat([]byte("x"), 5000)
	var gotCopy []byte
	var complete, over bool
	tee := newTeeBody(io.NopCloser(bytes.NewReader(src)), 1000, func(b []byte, c, o bool) { gotCopy, complete, over = b, c, o })
	delivered, err := io.ReadAll(tee)
	_ = tee.Close()
	if err != nil || !bytes.Equal(delivered, src) {
		t.Fatalf("caller must still receive everything (err %v, %d bytes)", err, len(delivered))
	}
	if !over || !complete || gotCopy != nil {
		t.Fatalf("oversized=%v complete=%v copy=%d bytes; want oversized, complete, no copy", over, complete, len(gotCopy))
	}
}

func TestTeeBodyExactlyAtCapIsNotOversized(t *testing.T) {
	src := bytes.Repeat([]byte("x"), 1000)
	var n int
	var over bool
	tee := newTeeBody(io.NopCloser(bytes.NewReader(src)), 1000, func(b []byte, _, o bool) { n, over = len(b), o })
	_, _ = io.ReadAll(tee)
	_ = tee.Close()
	if over || n != 1000 {
		t.Fatalf("oversized=%v, copied %d", over, n)
	}
}

func TestTeeBodyClosedEarlyOrFailedIsIncomplete(t *testing.T) {
	t.Run("closed before EOF", func(t *testing.T) {
		complete := true
		tee := newTeeBody(io.NopCloser(bytes.NewReader([]byte("0123456789"))), 100, func(_ []byte, c, _ bool) { complete = c })
		_, _ = tee.Read(make([]byte, 4))
		_ = tee.Close()
		if complete {
			t.Fatal("a body closed before EOF must not be complete")
		}
	})
	t.Run("read error", func(t *testing.T) {
		complete := true
		boom := errors.New("connection reset")
		tee := newTeeBody(io.NopCloser(iotest.TimeoutReader(bytes.NewReader([]byte("0123456789")))), 100, func(_ []byte, c, _ bool) { complete = c })
		_, _ = io.ReadAll(tee)
		_ = boom
		_ = tee.Close()
		if complete {
			t.Fatal("a body that failed mid-read must not be complete")
		}
	})
}

func TestTeeBodySnapshotWithoutCallback(t *testing.T) {
	tee := newTeeBody(io.NopCloser(bytes.NewReader([]byte("hello"))), 100, nil)
	_, _ = io.ReadAll(tee)
	if b, over := tee.snapshot(); string(b) != "hello" || over {
		t.Fatalf("snapshot = %q, %v", b, over)
	}
	_ = tee.Close()
}
