// Package statedir looks after the directory llmtap keeps beside a project
// for what must never be committed: the redaction salt and the run store.
package statedir

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// Ensure creates dir if it is missing and puts a .gitignore in it that
// ignores everything, itself included. An existing .gitignore is left as
// it is.
func Ensure(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("state directory: %w", err)
	}
	ignore := filepath.Join(dir, ".gitignore")
	if _, err := os.Stat(ignore); errors.Is(err, fs.ErrNotExist) {
		if err := os.WriteFile(ignore, []byte("*\n"), 0o644); err != nil { //nolint:gosec // not a secret, and git must be able to read it
			return fmt.Errorf("state directory: %w", err)
		}
	}
	return nil
}
