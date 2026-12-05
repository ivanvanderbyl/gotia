//go:build go1.27

package explain

import (
	"fmt"
	"io"
	"maps"
	"path"
	"slices"
	"strings"
)

// list names up to four tests.
func list(names []string) string {
	if len(names) == 0 {
		return "no test"
	}
	if len(names) > 4 {
		return fmt.Sprintf("%s and %d more", strings.Join(names[:4], ", "), len(names)-4)
	}
	return strings.Join(names, ", ")
}

// findGaps writes the findings, in source order.
func findGaps(rep *Report, in *instrumented, runs []*testRun) {
	add := func(line int, kind, format string, args ...any) {
		rep.Gaps = append(rep.Gaps, Gap{Line: line, Kind: kind, Text: fmt.Sprintf(format, args...)})
	}
	name := path.Base(rep.Package) + "." + rep.Function
	if len(runs) == 0 {
		add(rep.Line, GapUntested, "No test depends on %s: nothing a test binary runs refers to it, directly or through an interface it satisfies. It is untested.", name)
		return
	}
	saw := func(p *probe, outcome int) []string {
		var names []string
		for _, r := range runs {
			if r.outcomes[p.id*outcomeSlots+outcome] {
				names = append(names, r.display)
			}
		}
		return names
	}
	var all []string
	for _, r := range runs {
		if r.status == "fail" || r.status == "timeout" {
			add(rep.Line, GapFailing, "%s ends in a %s before any change is made, so what it shows about %s is unreliable.", r.display, r.status, name)
		}
		if r.status != "not run" {
			all = append(all, r.display)
		}
	}
	if len(rep.Called) == 0 {
		add(rep.Line, GapUntested, "%d tests depend on %s in the reference graph (%s), but none of the %d that were run executed it. No behaviour of the function is tested.",
			len(runs), name, list(all), len(all))
		return
	}

	// Arms that no test took. What lies inside one is not reported again.
	var dead [][2]int
	inDead := func(off int) bool {
		for _, d := range dead {
			if d[0] < off && off < d[1] {
				return true
			}
		}
		return false
	}
	unreached := map[int]bool{}
	arms := make([][]*probe, len(in.decisions))
	for _, p := range in.probes {
		if p.kind == kindArm {
			arms[p.decision] = append(arms[p.decision], p)
		}
	}
	for di, d := range in.decisions {
		if len(arms[di]) == 0 {
			continue
		}
		if inDead(arms[di][0].off) {
			unreached[di] = true
			continue
		}
		var taken []string
		for _, a := range arms[di] {
			taken = append(taken, saw(a, 0)...)
		}
		slices.Sort(taken)
		taken = slices.Compact(taken)
		markDead := func(a *probe) {
			if a.to > a.from {
				dead = append(dead, [2]int{a.from - 1, a.to})
			}
		}
		if len(taken) == 0 {
			unreached[di] = true
			switch d.kind {
			case "for", "range":
				add(d.line, GapArm, "The body of `%s` (line %d) never ran in any test.", d.source, d.line)
			case "func":
				add(d.line, GapArm, "The function literal at line %d was never called in any test.", d.line)
			case "select":
				add(d.line, GapArm, "No test completed the select at line %d.", d.line)
			default:
				add(d.line, GapArm, "No test reached `%s` (line %d).", d.source, d.line)
			}
			for _, a := range arms[di] {
				markDead(a)
			}
			continue
		}
		for _, a := range arms[di] {
			if len(saw(a, 0)) > 0 {
				continue
			}
			markDead(a)
			switch a.label {
			case "then":
				add(a.line, GapArm, "The body of `%s` (line %d) was never entered: the condition was false in every test that reached it (%s). Add a test that makes it true and asserts the result.", d.source, d.line, list(taken))
			case "else":
				add(a.line, GapArm, "The else branch of `%s` (line %d) was never taken: the condition was true in every test that reached it (%s). Add a test that makes it false and asserts the result.", d.source, d.line, list(taken))
			case "condition false (no else)":
				add(d.line, GapArm, "`%s` (line %d) was true in every test that reached it (%s). No test covers the case where the body is skipped.", d.source, d.line, list(taken))
			case "no case matched (no default)":
				add(d.line, GapArm, "Every test that reached `%s` (line %d) matched one of its cases (%s). No test covers a value that matches none.", d.source, d.line, list(taken))
			default:
				add(a.line, GapArm, "`%s` (line %d) of `%s` (line %d) was never taken; tests that reached the statement: %s. Add a test that takes it and asserts the result.", a.label, a.line, d.source, d.line, list(taken))
			}
		}
	}

	ci := 0
	for _, p := range in.probes {
		if (p.kind != kindCondition && p.kind != kindComparison) || p.level == 0 {
			continue
		}
		c := rep.Conditions[ci]
		ci++
		if inDead(p.off) || unreached[p.decision] {
			continue
		}
		where := ""
		if c.In != c.Expr {
			where = fmt.Sprintf(" in `%s`", c.In)
		}
		// With a single condition the arms of the statement already say
		// which outcome is missing.
		single := 0
		for _, q := range in.probes {
			if q.decision == p.decision && (q.kind == kindCondition || q.kind == kindComparison) {
				single++
			}
		}
		kind := in.decisions[p.decision].kind
		armsTell := single == 1 && (kind == "if" || kind == "for" && len(c.True) == 0)
		switch {
		case armsTell:
		case len(c.True) == 0 && len(c.False) == 0:
			add(p.line, GapCondition, "`%s`%s (line %d) was never evaluated: every test was decided by an operand before it, or did not reach it.", c.Expr, where, p.line)
			continue
		case len(c.False) == 0:
			add(p.line, GapCondition, "`%s`%s (line %d) was true every time it was evaluated (%s). No test makes it false.", c.Expr, where, p.line, list(c.True))
		case len(c.True) == 0:
			add(p.line, GapCondition, "`%s`%s (line %d) was false every time it was evaluated (%s). No test makes it true.", c.Expr, where, p.line, list(c.False))
		}
		if o := c.Ordering; o != nil && len(o.Equal) == 0 {
			var seen []string
			if len(o.Less) > 0 {
				seen = append(seen, fmt.Sprintf("%s less than %s (%s)", o.Left, o.Right, list(o.Less)))
			}
			if len(o.Greater) > 0 {
				seen = append(seen, fmt.Sprintf("%s greater than %s (%s)", o.Left, o.Right, list(o.Greater)))
			}
			add(p.line, GapBoundary, "`%s` (line %d) was evaluated with %s, but never with the two equal. Add a test at the boundary %s == %s and assert the result.",
				c.Expr, p.line, strings.Join(seen, " and with "), o.Left, o.Right)
		}
		for _, m := range c.Mutations {
			if m.Killed {
				continue
			}
			var evaluated []string
			for _, r := range runs {
				if r.status == "pass" && (r.outcomes[p.id*outcomeSlots+outcomeTrue] || r.outcomes[p.id*outcomeSlots+outcomeFalse]) {
					evaluated = append(evaluated, r.display)
				}
			}
			if m.Change == "negated" {
				add(p.line, GapUnasserted, "Inverting `%s` (line %d) made no test fail (%s still pass). The tests execute the condition but do not check what it decides, unless it cannot change any result.",
					c.Expr, p.line, list(evaluated))
			} else {
				add(p.line, GapUnasserted, "With the %s in `%s` (line %d) no test fails, although %s ran it with the operands equal. The result at the boundary is not checked.",
					m.Change, c.Expr, p.line, list(c.Ordering.Equal))
			}
		}
	}
	slices.SortStableFunc(rep.Gaps, func(a, b Gap) int { return a.Line - b.Line })
}

// limits says what the report leaves out.
func limits(in *instrumented, notRun int, mutate bool) []string {
	out := []string{
		"Outcomes are attributed to top-level tests and testify suite methods, not to subtests.",
		"Values in a `case a, b` list are not told apart, and neither are the values of a switch tag.",
	}
	if mutate {
		out = append(out, "A condition that survives inversion is either unchecked by the tests or unable to change a result; the report cannot tell which.")
	} else {
		out = append(out, "A test that takes a branch has executed it, which does not show that it checks the result. Run with --mutate to invert each condition and see whether a test notices.")
	}
	if notRun > 0 {
		out = append(out, fmt.Sprintf("%d tests that depend on the function were not run because of --max-tests or --max-packages; they may cover what is reported as missing.", notRun))
	}
	var lowered []string
	for _, p := range in.probes {
		if p.level == 0 {
			lowered = append(lowered, fmt.Sprintf("`%s` (line %d)", p.expr, p.line))
		} else if p.kind == kindComparison && p.level == 1 {
			lowered = append(lowered, fmt.Sprintf("the operands of `%s` (line %d)", p.expr, p.line))
		}
	}
	if len(lowered) > 0 {
		out = append(out, "The compiler did not accept a probe for "+strings.Join(lowered, ", ")+", so these are not observed.")
	}
	return out
}

// Write renders the report as text meant to be read by a person or a model.
func (rep *Report) Write(w io.Writer) {
	fmt.Fprintf(w, "# %s.%s (%s:%d-%d)\n\n", path.Base(rep.Package), rep.Function, rep.File, rep.Line, rep.End)
	counts := map[string]int{}
	for _, t := range rep.Tests {
		counts[t.Status]++
	}
	var parts []string
	for _, s := range []string{"pass", "fail", "timeout", "no tests ran", "not run"} {
		if counts[s] > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", counts[s], s))
		}
	}
	fmt.Fprintf(w, "Tests that depend on it: %d", len(rep.Tests))
	if len(parts) > 0 {
		fmt.Fprintf(w, " (%s)", strings.Join(parts, ", "))
	}
	fmt.Fprintf(w, ". Tests that executed it: %d.\n", len(rep.Called))

	fmt.Fprintf(w, "\n## Findings\n\n")
	if len(rep.Gaps) == 0 {
		fmt.Fprintln(w, "None: every branch was taken and every condition went both ways.")
	}
	for i, g := range rep.Gaps {
		fmt.Fprintf(w, "%d. [%s] %s:%d: %s\n", i+1, g.Kind, rep.File, g.Line, g.Text)
	}

	if len(rep.Decisions) > 0 {
		fmt.Fprintf(w, "\n## Branches\n\n")
	}
	for _, d := range rep.Decisions {
		fmt.Fprintf(w, "line %d: `%s`\n", d.Line, d.Source)
		for _, a := range d.Arms {
			fmt.Fprintf(w, "  - %s (line %d): %s\n", a.Label, a.Line, takenBy(a.Tests))
		}
	}
	if len(rep.Conditions) > 0 {
		fmt.Fprintf(w, "\n## Conditions\n\n")
	}
	for _, c := range rep.Conditions {
		fmt.Fprintf(w, "line %d: `%s`\n", c.Line, c.Expr)
		fmt.Fprintf(w, "  - true: %s\n  - false: %s\n", takenBy(c.True), takenBy(c.False))
		if o := c.Ordering; o != nil {
			fmt.Fprintf(w, "  - %s less than %s: %s\n  - equal: %s\n  - %s greater than %s: %s\n",
				o.Left, o.Right, takenBy(o.Less), takenBy(o.Equal), o.Left, o.Right, takenBy(o.Greater))
		}
		for _, m := range c.Mutations {
			if m.Killed {
				fmt.Fprintf(w, "  - %s: caught by %s\n", m.Change, list(m.By))
			} else {
				fmt.Fprintf(w, "  - %s: NOT CAUGHT by the %d tests that evaluate it\n", m.Change, m.Ran)
			}
		}
	}

	if len(rep.Tests) > 0 {
		fmt.Fprintf(w, "\n## Tests\n\n")
	}
	notRun := map[string]int{}
	for _, t := range rep.Tests {
		if t.Status == "not run" {
			notRun[t.Package]++
			continue
		}
		name := t.Name
		if t.Package != rep.Package {
			name = t.Package + "." + t.Name
		}
		note := ""
		if !t.Executed {
			note = " (did not execute the function)"
		}
		fmt.Fprintf(w, "- %s: %s%s\n", name, t.Status, note)
	}
	pkgs := slices.Sorted(maps.Keys(notRun))
	for i, pkg := range pkgs {
		if i == 10 {
			rest := 0
			for _, p := range pkgs[i:] {
				rest += notRun[p]
			}
			fmt.Fprintf(w, "- %d tests in %d more packages: not run\n", rest, len(pkgs)-i)
			break
		}
		fmt.Fprintf(w, "- %d tests in %s: not run\n", notRun[pkg], pkg)
	}
	fmt.Fprintf(w, "\n## Limits\n\n")
	for _, l := range rep.Limits {
		fmt.Fprintf(w, "- %s\n", l)
	}
}

func takenBy(names []string) string {
	if len(names) == 0 {
		return "NO TEST"
	}
	return list(names)
}
