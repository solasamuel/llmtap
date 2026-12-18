// Command covergate fails the build when statement coverage falls below a
// threshold. It reads a Go cover profile and checks rules of two forms:
//
//	internal/...=80     all packages under internal/, by total statements
//	internal/redact=95  one package
//
// A rule for a package that is not in the profile is skipped and reported,
// so thresholds can be declared before the package exists.
//
// Usage: covergate -profile coverage.out internal/...=80 internal/redact=95
package main

import (
	"bufio"
	"flag"
	"fmt"
	"io"
	"os"
	"path"
	"strconv"
	"strings"
)

type rule struct {
	pattern string // package path relative to the module, optionally ending in /...
	min     float64
}

func parseRules(args []string) ([]rule, error) {
	rules := make([]rule, 0, len(args))
	for _, a := range args {
		pattern, value, ok := strings.Cut(a, "=")
		if !ok || pattern == "" {
			return nil, fmt.Errorf("rule %q: want package=percent", a)
		}
		min, err := strconv.ParseFloat(value, 64)
		if err != nil || min < 0 || min > 100 {
			return nil, fmt.Errorf("rule %q: threshold must be a number from 0 to 100", a)
		}
		rules = append(rules, rule{pattern: pattern, min: min})
	}
	return rules, nil
}

type tally struct{ covered, total int }

func (t tally) percent() float64 {
	if t.total == 0 {
		return 100
	}
	return 100 * float64(t.covered) / float64(t.total)
}

// readProfile returns statement tallies per package, keyed by the package
// path relative to module ("." for the module root).
func readProfile(r io.Reader, module string) (map[string]tally, error) {
	type block struct {
		stmts int
		hit   bool
	}
	blocks := map[string]block{} // "file:range" -> block; a block can repeat across test binaries
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for line := 1; sc.Scan(); line++ {
		text := strings.TrimSpace(sc.Text())
		if text == "" || strings.HasPrefix(text, "mode:") {
			continue
		}
		fields := strings.Fields(text)
		if len(fields) != 3 || !strings.Contains(fields[0], ":") {
			return nil, fmt.Errorf("profile line %d: %q is not a coverage block", line, text)
		}
		stmts, err1 := strconv.Atoi(fields[1])
		count, err2 := strconv.Atoi(fields[2])
		if err1 != nil || err2 != nil {
			return nil, fmt.Errorf("profile line %d: %q is not a coverage block", line, text)
		}
		b := blocks[fields[0]]
		b.stmts = stmts
		b.hit = b.hit || count > 0
		blocks[fields[0]] = b
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(blocks) == 0 {
		return nil, fmt.Errorf("profile contains no coverage blocks")
	}

	pkgs := map[string]tally{}
	for key, b := range blocks {
		file := key[:strings.LastIndex(key, ":")]
		pkg := path.Dir(strings.TrimPrefix(strings.TrimPrefix(file, module), "/"))
		t := pkgs[pkg]
		t.total += b.stmts
		if b.hit {
			t.covered += b.stmts
		}
		pkgs[pkg] = t
	}
	return pkgs, nil
}

// gate checks every rule against the profile and returns a report with one
// line per rule and whether all rules passed.
func gate(profile io.Reader, module string, rules []rule) (report string, ok bool, err error) {
	pkgs, err := readProfile(profile, module)
	if err != nil {
		return "", false, err
	}
	var b strings.Builder
	ok = true
	for _, r := range rules {
		var t tally
		matched := false
		if tree, isTree := strings.CutSuffix(r.pattern, "/..."); isTree {
			for pkg, pt := range pkgs {
				if pkg == tree || strings.HasPrefix(pkg, tree+"/") {
					t.covered += pt.covered
					t.total += pt.total
					matched = true
				}
			}
		} else {
			t, matched = pkgs[r.pattern]
		}
		switch {
		case !matched:
			fmt.Fprintf(&b, "SKIP  %-24s not in the profile (no such package yet)\n", r.pattern)
		case t.percent() < r.min:
			ok = false
			fmt.Fprintf(&b, "FAIL  %-24s %.1f%% is below the %g%% threshold (%d of %d statements)\n", r.pattern, t.percent(), r.min, t.covered, t.total)
		default:
			fmt.Fprintf(&b, "ok    %-24s %.1f%% (threshold %g%%)\n", r.pattern, t.percent(), r.min)
		}
	}
	return b.String(), ok, nil
}

func main() {
	profilePath := flag.String("profile", "coverage.out", "Go cover profile to check")
	module := flag.String("module", "github.com/solasamuel/llmtap", "module path to strip from file names")
	flag.Parse()
	os.Exit(run(*profilePath, *module, flag.Args(), os.Stdout, os.Stderr))
}

// run returns the exit code: 0 all rules met, 1 a rule failed, 2 bad input.
func run(profilePath, module string, args []string, stdout, stderr io.Writer) int {
	rules, err := parseRules(args)
	if err != nil {
		fmt.Fprintln(stderr, "covergate:", err)
		return 2
	}
	f, err := os.Open(profilePath)
	if err != nil {
		fmt.Fprintln(stderr, "covergate:", err)
		return 2
	}
	defer func() { _ = f.Close() }()
	report, ok, err := gate(f, module, rules)
	if err != nil {
		fmt.Fprintln(stderr, "covergate:", err)
		return 2
	}
	fmt.Fprint(stdout, report)
	if !ok {
		return 1
	}
	return 0
}
