package cli

import (
	"fmt"
	"os"
	"testing"
)

// record keeps its salt in a state directory that defaults to .llmtap in
// the working directory. The tests run in a scratch directory so that they
// never write into the source tree.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "llmtap-cli-test")
	if err == nil {
		err = os.Chdir(dir)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := m.Run()
	_ = os.Chdir(os.TempDir())
	_ = os.RemoveAll(dir)
	os.Exit(code)
}
