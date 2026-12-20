package mcpserver

import (
	"fmt"
	"unicode/utf8"
)

// Budget bounds the text the cases tool returns, in characters. The text
// of a case is its system prompt, its messages and its output.
type Budget struct {
	Field int // the most one field may hold
	Total int // the most all cases together may hold
}

// DefaultBudget keeps a full reply of 50 cases near 12,000 tokens.
var DefaultBudget = Budget{Field: 2000, Total: 48000}

// minField is how short a field may be cut when the total is tight.
const minField = 200

// Fit cuts the cases to the budget in place and reports whether anything
// was cut.
//
// Every field is first cut to Field. If the cases together are still over
// Total, each gets an equal share, and a case over its share is cut
// harder: its fields are halved down to minField, and then its earliest
// messages are left out, the last one staying. A case under its share is
// not touched. The total holds as long as a share is at least three
// fields of minField.
func (b Budget) Fit(cases []Case) bool {
	cut := false
	for i := range cases {
		if cases[i].cutFields(b.Field) {
			cut = true
		}
	}
	total := 0
	for _, c := range cases {
		total += c.size()
	}
	if len(cases) == 0 || total <= b.Total {
		return cut
	}
	share := b.Total / len(cases)
	for i := range cases {
		c := &cases[i]
		for limit := b.Field / 2; c.size() > share && limit >= minField; limit /= 2 {
			c.cutFields(limit)
		}
		if c.size() > share {
			c.cutFields(minField)
		}
		for c.size() > share && len(c.Messages) > 1 {
			c.Messages = c.Messages[1:]
			c.Omitted++
			c.Truncated = true
		}
	}
	return true
}

func (c *Case) size() int {
	n := utf8.RuneCountInString(c.System) + utf8.RuneCountInString(c.Output)
	for _, m := range c.Messages {
		n += utf8.RuneCountInString(m.Text)
	}
	return n
}

// cutFields cuts every field of the case to limit characters.
func (c *Case) cutFields(limit int) bool {
	cut := false
	apply := func(s *string) {
		if short, ok := cutText(*s, limit); ok {
			*s, cut = short, true
		}
	}
	apply(&c.System)
	apply(&c.Output)
	for i := range c.Messages {
		apply(&c.Messages[i].Text)
	}
	if cut {
		c.Truncated = true
	}
	return cut
}

// cutText shortens s to at most limit characters, the marker included.
// The marker says how many characters of the text are missing; when a
// text that was already cut is cut again, the count is of what this cut
// removed.
func cutText(s string, limit int) (string, bool) {
	n := utf8.RuneCountInString(s)
	if n <= limit {
		return s, false
	}
	// The marker's own length depends on the count it carries, which
	// depends on how much is kept: allow for the longest it can be.
	room := limit - len([]rune(marker(n)))
	if room < 0 {
		room = 0
	}
	runes := []rune(s)
	return string(runes[:room]) + marker(n-room), true
}

func marker(missing int) string { return fmt.Sprintf(" … [cut: %d more characters]", missing) }
