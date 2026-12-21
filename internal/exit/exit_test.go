package exit

import (
	"errors"
	"fmt"
	"testing"
)

// TC-001: exit-code mapping table (AC1.1.3).
func TestCode(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want int
	}{
		{"nil", nil, OK},
		{"regression", Regressionf("4 cases regressed"), Regression},
		{"usage", Usagef("unknown flag"), Usage},
		{"runtime", Runtimef("upstream unreachable"), Runtime},
		{"wrapped usage", fmt.Errorf("loading config: %w", Usagef("bad url")), Usage},
		{"wrapped regression", fmt.Errorf("gate: %w", Regressionf("regressed")), Regression},
		{"double wrapped runtime", fmt.Errorf("a: %w", fmt.Errorf("b: %w", Runtimef("boom"))), Runtime},
		{"untyped error is a runtime failure", errors.New("plain"), Runtime},
		{"WithKind on a plain error", WithKind(KindUsage, errors.New("plain")), Usage},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Code(tt.err); got != tt.want {
				t.Fatalf("Code(%v) = %d, want %d", tt.err, got, tt.want)
			}
		})
	}
}

func TestKindOf(t *testing.T) {
	if _, ok := KindOf(errors.New("plain")); ok {
		t.Fatal("plain error must have no kind")
	}
	k, ok := KindOf(fmt.Errorf("wrap: %w", Usagef("x")))
	if !ok || k != KindUsage {
		t.Fatalf("KindOf = %v, %v; want KindUsage, true", k, ok)
	}
}

func TestErrorKeepsMessageAndCause(t *testing.T) {
	cause := errors.New("disk full")
	err := WithKind(KindRuntime, cause)
	if err.Error() != "disk full" {
		t.Fatalf("message = %q", err.Error())
	}
	if !errors.Is(err, cause) {
		t.Fatal("cause must be reachable through Unwrap")
	}
	if WithKind(KindRuntime, nil) != nil {
		t.Fatal("WithKind(nil) must stay nil")
	}
}
