package redact

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// TC-055: the salt lives in its own ignored directory, not in the store
// (AC4.2.3).
func TestLoadSaltCreatesItOnceAndKeepsItOutOfGit(t *testing.T) {
	dir := filepath.Join(t.TempDir(), ".llmtap")
	salt, err := LoadSalt(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(salt) != 32 {
		t.Errorf("salt is %d bytes, want 32", len(salt))
	}
	again, err := LoadSalt(dir)
	if err != nil || !bytes.Equal(salt, again) {
		t.Errorf("second load gave another salt (%v)", err)
	}
	ignore, err := os.ReadFile(filepath.Join(dir, ".gitignore"))
	if err != nil || string(ignore) != "*\n" {
		t.Errorf(".gitignore = %q, %v; everything in the directory must be ignored", ignore, err)
	}
	if runtime.GOOS != "windows" {
		for name, want := range map[string]os.FileMode{"salt": 0o600, "": 0o700} {
			info, err := os.Stat(filepath.Join(dir, name))
			if err != nil || info.Mode().Perm() != want {
				t.Errorf("%q mode = %v, %v; want %v", name, info.Mode().Perm(), err, want)
			}
		}
	}
	other, err := LoadSalt(filepath.Join(t.TempDir(), "elsewhere"))
	if err != nil || bytes.Equal(salt, other) {
		t.Errorf("two directories share a salt (%v)", err)
	}
}

func TestLoadSaltKeepsAnExistingGitignore(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("salt\nruns.db\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadSalt(dir); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, ".gitignore")); string(got) != "salt\nruns.db\n" {
		t.Errorf(".gitignore was overwritten: %q", got)
	}
}

// A damaged salt is an error. Quietly making a new one would change every
// placeholder from then on.
func TestLoadSaltRejectsADamagedFile(t *testing.T) {
	for name, content := range map[string]string{"empty": "", "not hex": "zz-not-hex\n", "too short": "abcd\n"} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "salt"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadSalt(dir); err == nil {
			t.Errorf("%s: accepted", name)
		}
		if got, _ := os.ReadFile(filepath.Join(dir, "salt")); string(got) != content {
			t.Errorf("%s: the file was rewritten", name)
		}
	}
}

func TestLoadSaltReportsAnUnusableDirectory(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadSalt(filepath.Join(file, "sub")); err == nil {
		t.Error("a directory under a regular file was accepted")
	}
}

func TestLoadSaltReportsAnUnwritableDirectory(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("needs POSIX permissions and a non-root user")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if _, err := LoadSalt(dir); err == nil {
		t.Error("a salt was created in a directory that cannot be written")
	}
	// A salt that exists but cannot be read is an error too, not a reason
	// to make a new one.
	other := t.TempDir()
	if _, err := LoadSalt(other); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(other, "salt"), 0o000); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadSalt(other); err == nil {
		t.Error("an unreadable salt was replaced or ignored")
	}
}
