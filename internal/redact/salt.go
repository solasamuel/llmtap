package redact

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

const saltBytes = 32

// LoadSalt returns the placeholder salt kept in dir, creating the
// directory and the salt the first time. The directory gets a .gitignore
// that ignores everything in it: the salt must never be committed beside a
// store, because with it a guessed value can be confirmed against a
// placeholder.
//
// A salt file that exists but cannot be used is an error. Replacing it
// quietly would change every placeholder from then on.
func LoadSalt(dir string) ([]byte, error) {
	path := filepath.Join(dir, "salt")
	if salt, err := readSalt(path); err == nil || !errors.Is(err, fs.ErrNotExist) {
		return salt, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("redaction salt: %w", err)
	}
	ignore := filepath.Join(dir, ".gitignore")
	if _, err := os.Stat(ignore); errors.Is(err, fs.ErrNotExist) {
		if err := os.WriteFile(ignore, []byte("*\n"), 0o644); err != nil { //nolint:gosec // not a secret, and git must be able to read it
			return nil, fmt.Errorf("redaction salt: %w", err)
		}
	}
	salt := make([]byte, saltBytes)
	if _, err := rand.Read(salt); err != nil {
		return nil, fmt.Errorf("redaction salt: %w", err)
	}
	// O_EXCL: if another process created the file first, use theirs.
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return readSalt(path)
	}
	if err != nil {
		return nil, fmt.Errorf("redaction salt: %w", err)
	}
	if _, err := file.WriteString(hex.EncodeToString(salt) + "\n"); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("redaction salt: %w", err)
	}
	if err := file.Close(); err != nil {
		return nil, fmt.Errorf("redaction salt: %w", err)
	}
	return salt, nil
}

func readSalt(path string) ([]byte, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	salt, err := hex.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil {
		return nil, fmt.Errorf("redaction salt %s is not hex; restore it or delete it to start a new one (placeholders will change)", path)
	}
	if len(salt) < minSalt {
		return nil, fmt.Errorf("redaction salt %s is too short; restore it or delete it to start a new one (placeholders will change)", path)
	}
	return salt, nil
}
