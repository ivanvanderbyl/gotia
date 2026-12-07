//go:build go1.27

package plan

import (
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
)

// maxLine keeps each line well inside the command-line limit of xargs.
const maxLine = 60000

// Lines renders the plan as `go test` argument lists, one per line, for
// `xargs -r -L1 go test`. No lines means there is nothing to run.
//
// With perPackage unset, packages that need a -run filter share one
// invocation whose filter is the union of theirs. A test then also runs in
// another package of the group if it has the same name there, which only
// ever adds tests.
func (p *Plan) Lines(perPackage bool) []string {
	if p.Full != nil {
		return []string{strings.Join(p.Patterns, " ")}
	}
	var lines []string
	var whole []string
	type filtered struct {
		pkg     string
		pattern string
	}
	var some []filtered
	for _, pkg := range p.Packages {
		if pkg.Whole {
			whole = append(whole, pkg.Package)
			continue
		}
		names := make([]string, len(pkg.Tests))
		for i, t := range pkg.Tests {
			names[i] = t.Name
		}
		some = append(some, filtered{pkg.Package, RunPattern(names)})
	}
	flush := func(args []string) {
		if len(args) > 0 {
			lines = append(lines, strings.Join(args, " "))
		}
	}
	var cur []string
	size := 0
	for _, pkg := range whole {
		if size+len(pkg) > maxLine {
			flush(cur)
			cur, size = nil, 0
		}
		cur = append(cur, pkg)
		size += len(pkg) + 1
	}
	flush(cur)

	if perPackage {
		for _, f := range some {
			lines = append(lines, "-run="+f.pattern+" "+f.pkg)
		}
		return lines
	}
	var pats, pkgs []string
	size = 0
	emit := func() {
		if len(pkgs) > 0 {
			slices.Sort(pats)
			lines = append(lines, "-run="+strings.Join(slices.Compact(pats), "|")+" "+strings.Join(pkgs, " "))
		}
		pats, pkgs, size = nil, nil, 0
	}
	for _, f := range some {
		if size+len(f.pattern)+len(f.pkg) > maxLine {
			emit()
		}
		pats = append(pats, f.pattern)
		pkgs = append(pkgs, f.pkg)
		size += len(f.pattern) + len(f.pkg) + 2
	}
	emit()
	return lines
}

// Shard returns the part of the plan that runs in the given packages, for
// one shard of a split by package such as `depot tests split`. A package
// of the plan runs in the shards it is given to, so shards that are given
// every package of the plan between them run every test it selects.
// Packages the plan does not select are left out. Of a full-suite plan,
// every package given runs in full.
func (p *Plan) Shard(pkgs []string) *Plan {
	s := *p
	s.Packages = []PackagePlan{}
	seen := map[string]bool{}
	if p.Full != nil {
		s.Full = nil
		for _, pkg := range pkgs {
			if !seen[pkg] {
				seen[pkg] = true
				s.Packages = append(s.Packages, PackagePlan{Package: pkg, Whole: true, Reason: p.Full.Reason})
			}
		}
		return &s
	}
	for _, pkg := range pkgs {
		seen[pkg] = true
	}
	for _, pp := range p.Packages {
		if seen[pp.Package] {
			s.Packages = append(s.Packages, pp)
		}
	}
	return &s
}

// Runs reports whether the plan runs any test.
func (p *Plan) Runs() bool { return p.Full != nil || len(p.Packages) > 0 }

// Unplanned returns the packages among pkgs that the plan does not select,
// in the order given. Shard leaves them out, so a shard whose packages come
// from another plan would pass without running them. A full-suite plan
// selects every package.
func (p *Plan) Unplanned(pkgs []string) []string {
	if p.Full != nil {
		return nil
	}
	planned := map[string]bool{}
	for _, pp := range p.Packages {
		planned[pp.Package] = true
	}
	var missing []string
	for _, pkg := range pkgs {
		if !planned[pkg] {
			missing = append(missing, pkg)
		}
	}
	return missing
}

// ShardCount returns how many shards to split candidates packages across:
// one for every size packages or part of that, and at most the limit. It is
// 0 when there are no candidates, and a size below 1 counts as 1.
func ShardCount(candidates, limit, size int) int {
	if candidates <= 0 || limit <= 0 {
		return 0
	}
	if size < 1 {
		size = 1
	}
	return min(limit, (candidates+size-1)/size)
}

// Deal splits the candidates across n shards by dealing them in turn. It
// knows nothing about how long a package takes, so the shards are balanced
// by count only.
func Deal(candidates []string, n int) [][]string {
	shards := make([][]string, n)
	for i, pkg := range candidates {
		shards[i%n] = append(shards[i%n], pkg)
	}
	return shards
}

// RunPattern builds a -run value that matches exactly the named tests,
// where a name is "Test" or "Test/Sub". The testing package splits the
// value on "|" outside brackets into alternatives, and each alternative on
// "/" into one expression per level of the test name.
func RunPattern(names []string) string {
	var top []string
	subs := map[string][]string{}
	for _, n := range names {
		if parent, sub, ok := strings.Cut(n, "/"); ok {
			subs[parent] = append(subs[parent], regexp.QuoteMeta(sub))
		} else {
			top = append(top, regexp.QuoteMeta(n))
		}
	}
	var alts []string
	if len(top) > 0 {
		slices.Sort(top)
		alts = append(alts, "^("+strings.Join(top, "|")+")$")
	}
	parents := make([]string, 0, len(subs))
	for parent := range subs {
		parents = append(parents, parent)
	}
	slices.Sort(parents)
	for _, parent := range parents {
		slices.Sort(subs[parent])
		alts = append(alts, "^"+regexp.QuoteMeta(parent)+"$/^("+strings.Join(subs[parent], "|")+")$")
	}
	return strings.Join(alts, "|")
}

// Summary writes a short account of the plan for a person reading CI logs.
func (p *Plan) Summary(w io.Writer) {
	if p.Full != nil {
		fmt.Fprintf(w, "gotia: full suite: %s\n", p.Full.Reason)
		p.Since.summary(w)
		return
	}
	s := p.Stats
	if len(p.Packages) == 0 {
		fmt.Fprintf(w, "gotia: no test can observe this change (%d files, %d test packages, %d ms)\n", len(p.Files), s.TestPackages, s.Millis)
	} else {
		fmt.Fprintf(w, "gotia: %d of %d test packages: %d in full (%d tests), %d tests selected in the rest; the suite has %d tests (%d ms, index %d/%d cached)\n",
			s.SelectedPackages, s.TestPackages, s.WholePackages, s.WholeTests, s.SelectedTests, s.TotalTests, s.Millis, s.Index.CacheHits, s.Index.Variants)
	}
	reasons := map[string]int{}
	for _, pkg := range p.Packages {
		if pkg.Whole {
			reasons[pkg.Reason]++
		}
	}
	type rc struct {
		reason string
		n      int
	}
	var top []rc
	for r, n := range reasons {
		top = append(top, rc{r, n})
	}
	slices.SortFunc(top, func(a, b rc) int {
		if a.n != b.n {
			return b.n - a.n
		}
		return strings.Compare(a.reason, b.reason)
	})
	for i, r := range top {
		if i == 5 {
			fmt.Fprintf(w, "gotia:   ... and %d more reasons\n", len(top)-i)
			break
		}
		fmt.Fprintf(w, "gotia:   %d in full: %s\n", r.n, r.reason)
	}
	p.Since.summary(w)
	for _, c := range p.Changed {
		if c.Coverage == "none" {
			fmt.Fprintf(w, "gotia: no test depends on %s %s.%s (%s:%d)\n", c.Kind, c.Package, c.Name, c.File, c.Line)
		}
	}
}

// describe says in one sentence what the comparison with the later revision
// did to the plan.
func (s *Since) describe() string {
	rev := s.Revision
	if len(rev) > 12 {
		rev = rev[:12]
	}
	count := func(sel Selected) string {
		if sel.FullSuite {
			return "every test"
		}
		return fmt.Sprintf("%s in %s", plural(sel.Tests, "test"), plural(sel.Packages, "package"))
	}
	switch {
	case s.Skipped != "":
		return fmt.Sprintf("not narrowed to the change since %s, so the plan covers the whole change: %s", rev, s.Skipped)
	case s.Change.FullSuite:
		return fmt.Sprintf("the change since %s can affect every test, so the plan covers the whole change", rev)
	default:
		return fmt.Sprintf("narrowed to the change since %s: the whole change selects %s and the change since then %s", rev, count(s.WholeChange), count(s.Change))
	}
}

func (s *Since) summary(w io.Writer) {
	if s != nil {
		fmt.Fprintf(w, "gotia: %s\n", s.describe())
	}
}
