package redact

import (
	"regexp"
	"sort"
	"strings"
)

// detector is one built-in rule. Go's regexp is thorough but not fast, and
// running each expression over every string would cost more than the rest
// of the capture path put together. So a detector first finds a literal
// anchor with strings.Index, which is very fast, and only then runs its
// expression, anchored at that position.
type detector struct {
	name    string
	anchors []string       // literals a match starts with
	word    bool           // the match must not follow a letter, digit or underscore
	re      *regexp.Regexp // anchored with ^
	// replace returns the replacement for a match, or ok=false to leave it.
	replace func(e *Engine, m string) (out string, ok bool)
}

func hasDigit(s string) bool { return strings.ContainsAny(s, "0123456789") }

func asSecret(typ string) func(*Engine, string) (string, bool) {
	return func(_ *Engine, _ string) (string, bool) { return secret(typ), true }
}

var bearerRE = regexp.MustCompile(`^(?i)(bearer\s+)([A-Za-z0-9._~+/=-]{16,})`)

// detectors run in this order. Credentials come first so that "Bearer
// sk-…" and "Bearer eyJ…" are named for what they are.
var detectors = []detector{
	{
		name:    "api_key",
		anchors: []string{"sk-", "AIza", "ghp_", "gho_", "ghu_", "ghs_", "ghr_", "github_pat_", "xox", "sk_live_", "sk_test_", "rk_live_", "rk_test_", "hf_"},
		word:    true,
		re: regexp.MustCompile(`^(?:` +
			`sk-[A-Za-z0-9_-]{20,}` + // Anthropic, OpenAI and compatible providers
			`|AIza[0-9A-Za-z_-]{35}` + // Google
			`|gh[pousr]_[A-Za-z0-9]{36,}|github_pat_[A-Za-z0-9_]{50,}` + // GitHub
			`|xox[abprs]-[A-Za-z0-9-]{10,}` + // Slack
			`|[rs]k_(?:live|test)_[A-Za-z0-9]{16,}` + // Stripe
			`|hf_[A-Za-z0-9]{30,}` + // Hugging Face
			`)`),
		// Every real key has digits in it; "sk-learn-is-a-great-library" does not.
		replace: func(_ *Engine, m string) (string, bool) { return secret("api_key"), hasDigit(m) },
	},
	{
		name:    "jwt",
		anchors: []string{"eyJ"},
		word:    true,
		re:      regexp.MustCompile(`^eyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]*`),
		replace: asSecret("jwt"),
	},
	{
		name:    "bearer",
		anchors: []string{"Bearer", "bearer", "BEARER"},
		word:    true,
		re:      bearerRE,
		// The word stays; the token goes. A token has digits in it, which
		// is what tells it from "Bearer authentication is required".
		replace: func(_ *Engine, m string) (string, bool) {
			parts := bearerRE.FindStringSubmatch(m)
			return parts[1] + secret("bearer"), hasDigit(parts[2])
		},
	},
	{
		name:    "aws_key",
		anchors: []string{"AKIA", "ASIA", "ABIA", "ACCA"},
		word:    true,
		re:      regexp.MustCompile(`^(?:AKIA|ASIA|ABIA|ACCA)[0-9A-Z]{16}\b`),
		replace: asSecret("aws_key"),
	},
	{
		name:    "private_key",
		anchors: []string{"-----BEGIN "},
		// A key cut off before its END line is redacted to the end of the string.
		re:      regexp.MustCompile(`^(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?(?:-----END [A-Z0-9 ]*PRIVATE KEY-----|\z)`),
		replace: asSecret("private_key"),
	},
}

// domainRE is the part of an email address after the @, anchored.
var domainRE = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?(?:\.[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?)*\.[A-Za-z]{2,}`)

// detect applies the built-in rules to the parts of s that are not
// already placeholders.
func (e *Engine) detect(s string, f Findings) string {
	if len(s) < 6 { // shorter than anything a rule describes
		return s
	}
	return e.outsidePlaceholders(s, func(gap string) string {
		for i := range detectors {
			gap = e.run(&detectors[i], gap, f)
		}
		gap = e.emails(gap, f)
		return e.cards(gap, f)
	})
}

type match struct {
	start, end int
	with       string
}

// run applies one detector to s.
func (e *Engine) run(d *detector, s string, f Findings) string {
	var found []match
	for _, anchor := range d.anchors {
		for pos := 0; pos < len(s); {
			i := strings.Index(s[pos:], anchor)
			if i < 0 {
				break
			}
			start := pos + i
			pos = start + 1
			if d.word && start > 0 && isWord(s[start-1]) {
				continue
			}
			loc := d.re.FindStringIndex(s[start:])
			if loc == nil {
				continue
			}
			out, ok := d.replace(e, s[start:start+loc[1]])
			if !ok {
				continue
			}
			found = append(found, match{start, start + loc[1], out})
			pos = start + loc[1]
		}
	}
	return splice(s, found, d.name, f)
}

// splice replaces the matches in s, earliest first, dropping any that
// overlaps one already taken.
func splice(s string, found []match, rule string, f Findings) string {
	if len(found) == 0 {
		return s
	}
	sort.Slice(found, func(i, j int) bool { return found[i].start < found[j].start })
	var b strings.Builder
	last := 0
	for _, m := range found {
		if m.start < last {
			continue
		}
		f[rule]++
		b.WriteString(s[last:m.start])
		b.WriteString(m.with)
		last = m.end
	}
	b.WriteString(s[last:])
	return b.String()
}

func isLocalPart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || isDigit(c) || strings.IndexByte("._%+-", c) >= 0
}

// emails replaces email addresses. Each @ is a candidate: the local part
// is read leftwards from it and the domain rightwards.
func (e *Engine) emails(s string, f Findings) string {
	var found []match
	for pos := 0; pos < len(s); {
		i := strings.IndexByte(s[pos:], '@')
		if i < 0 {
			break
		}
		at := pos + i
		pos = at + 1
		start := at
		for start > 0 && isLocalPart(s[start-1]) {
			start--
		}
		if n := len(found); n > 0 && start < found[n-1].end {
			start = found[n-1].end
		}
		if start == at {
			continue
		}
		loc := domainRE.FindStringIndex(s[at+1:])
		if loc == nil {
			continue
		}
		end := at + 1 + loc[1]
		found = append(found, match{start, end, e.keyed("email", strings.ToLower(s[start:end]))})
		pos = end
	}
	return splice(s, found, "email", f)
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func isWord(c byte) bool {
	return isDigit(c) || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

// Card numbers are 13 to 19 digits, optionally in groups separated by a
// single space or hyphen.
const (
	minCard = 13
	maxCard = 19
)

// cards replaces payment card numbers. A candidate must start with a digit
// card networks issue under (2 to 6) and pass the Luhn check; that keeps
// timestamps, order numbers and phone numbers out.
func (e *Engine) cards(s string, f Findings) string {
	var b strings.Builder
	last := 0
	type span struct{ start, end int }
	var groups []span
	for i := 0; i < len(s); {
		if !isDigit(s[i]) {
			i++
			continue
		}
		if i > 0 && isWord(s[i-1]) { // part of a word or identifier
			for i < len(s) && isWord(s[i]) {
				i++
			}
			continue
		}
		// Collect the run of digit groups that starts here.
		groups = groups[:0]
		for {
			j := i
			for j < len(s) && isDigit(s[j]) {
				j++
			}
			groups = append(groups, span{i, j})
			i = j
			if j+1 < len(s) && (s[j] == ' ' || s[j] == '-') && isDigit(s[j+1]) {
				i = j + 1
				continue
			}
			break
		}
		if i < len(s) && isWord(s[i]) { // the last group runs into a word
			groups = groups[:len(groups)-1]
			for i < len(s) && isWord(s[i]) {
				i++
			}
		}
		// A card may sit inside a longer run ("ref 12 4111 1111 1111 1111"),
		// so try each window of groups, longest first.
		for a := 0; a < len(groups); a++ {
			for z := min(a+maxCard, len(groups)) - 1; z >= a; z-- {
				digits := digitsOf(s, groups[a].start, groups[z].end)
				if len(digits) < minCard || len(digits) > maxCard || digits[0] < '2' || digits[0] > '6' || !luhn(digits) {
					continue
				}
				f["card"]++
				b.WriteString(s[last:groups[a].start])
				b.WriteString(e.keyed("card", digits))
				last = groups[z].end
				a = z
				break
			}
		}
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

// digitsOf returns the digits of s[start:end], or "" if there are more
// than a card can have.
func digitsOf(s string, start, end int) string {
	if end-start > 2*maxCard {
		return ""
	}
	out := make([]byte, 0, maxCard)
	for i := start; i < end; i++ {
		if isDigit(s[i]) {
			if len(out) == maxCard {
				return ""
			}
			out = append(out, s[i])
		}
	}
	return string(out)
}

func luhn(digits string) bool {
	sum := 0
	for i, double := len(digits)-1, false; i >= 0; i, double = i-1, !double {
		d := int(digits[i] - '0')
		if double {
			if d *= 2; d > 9 {
				d -= 9
			}
		}
		sum += d
	}
	return sum%10 == 0
}
