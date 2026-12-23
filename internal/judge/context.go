package judge

import "fmt"

// VerdictRoom is how many tokens of a judge's context are kept free for
// its answer: a verdict is an outcome, a score and a sentence of reason.
const VerdictRoom = 256

// ScaleLimits scales the section budgets down, in the proportions of
// DefaultLimits, so that the request and the two answers add up to no
// more than budget tokens. It is for a judge with a small context. A
// budget of 0, or one above the default budgets, gives DefaultLimits:
// the budget is a way to shrink a prompt, never to grow one.
func ScaleLimits(budget int) Limits {
	total := DefaultLimits.ContextTokens + 2*DefaultLimits.OutputTokens
	if budget <= 0 || budget >= total {
		return DefaultLimits
	}
	context := DefaultLimits.ContextTokens * budget / total
	return Limits{ContextTokens: context, OutputTokens: context * DefaultLimits.OutputTokens / DefaultLimits.ContextTokens}
}

// LargestPrompt estimates, in tokens, the largest judge prompt that the
// comparisons would be rendered to under the limits.
func LargestPrompt(inputs []Input, lim Limits) int {
	largest := 0
	for _, in := range inputs {
		largest = max(largest, Tokens(Render(in, lim)))
	}
	return largest
}

// CheckContext reports whether a judge prompt of the given size fits a
// context of the given size with room left for the verdict. The error
// names both numbers. A context of 0 is unknown and refuses nothing.
func CheckContext(prompt, context int) error {
	if context <= 0 || prompt+VerdictRoom <= context {
		return nil
	}
	return fmt.Errorf("the largest judge prompt of this run is about %d tokens, and the judge's server has a context of %d tokens, of which %d are kept for the verdict", prompt, context, VerdictRoom)
}
