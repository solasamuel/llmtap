// Package exit defines llmtap's process exit codes and the error kinds that
// map to them. Code is the only place an error becomes an exit code.
package exit

import (
	"errors"
	"fmt"
)

// Process exit codes. They are a contract that CI depends on.
const (
	OK         = 0 // success
	Regression = 1 // the regression gate failed
	Usage      = 2 // bad flags or configuration
	Runtime    = 3 // the work could not be completed
)

// Kind classifies an error by the exit code it produces.
type Kind int

const (
	KindRegression Kind = Regression
	KindUsage      Kind = Usage
	KindRuntime    Kind = Runtime
)

// Error is an error carrying a Kind.
type Error struct {
	Kind Kind
	Err  error
}

func (e *Error) Error() string { return e.Err.Error() }
func (e *Error) Unwrap() error { return e.Err }

// WithKind attaches a kind to err. A nil err stays nil.
func WithKind(k Kind, err error) error {
	if err == nil {
		return nil
	}
	return &Error{Kind: k, Err: err}
}

// Usagef returns a usage or configuration error (exit 2).
func Usagef(format string, a ...any) error { return WithKind(KindUsage, fmt.Errorf(format, a...)) }

// Runtimef returns a runtime or infrastructure error (exit 3).
func Runtimef(format string, a ...any) error { return WithKind(KindRuntime, fmt.Errorf(format, a...)) }

// Regressionf returns a gate failure (exit 1).
func Regressionf(format string, a ...any) error {
	return WithKind(KindRegression, fmt.Errorf(format, a...))
}

// KindOf reports the kind of the outermost typed error in err's chain.
func KindOf(err error) (Kind, bool) {
	var e *Error
	if errors.As(err, &e) {
		return e.Kind, true
	}
	return 0, false
}

// Code maps an error to a process exit code. An error with no kind is a
// runtime failure: an unclassified error must never look like success or
// like a confirmed regression.
func Code(err error) int {
	if err == nil {
		return OK
	}
	if k, ok := KindOf(err); ok {
		return int(k)
	}
	return Runtime
}
