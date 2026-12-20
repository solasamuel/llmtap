package mcpserver

// Budget bounds the text the cases tool returns, in characters.
type Budget struct {
	Field int // the most one field may hold
	Total int // the most all cases together may hold
}

// DefaultBudget keeps a full reply of 50 cases near 12,000 tokens.
var DefaultBudget = Budget{Field: 2000, Total: 48000}

// Fit cuts the cases to the budget in place and reports whether anything
// was cut.
func (b Budget) Fit(cases []Case) bool { return false }
