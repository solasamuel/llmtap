package model

import (
	"strings"
	"testing"
)

// TC-266: an agent label is at most 64 bytes of letters, digits, ".", "_"
// and "-" (AC15.1.1).
func TestValidAgent(t *testing.T) {
	for _, ok := range []string{"planner", "Scribe.v2", "hat_3-b", "a", strings.Repeat("a", 64)} {
		if !ValidAgent(ok) {
			t.Errorf("%q refused", ok)
		}
	}
	for _, bad := range []string{"", "two words", strings.Repeat("a", 65), "plan\nner", "hat/3", "café", "a,b", "x\x00"} {
		if ValidAgent(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
}
