//go:build go1.27

package plan

import (
	"slices"
	"strings"
)

// Since says how a plan was narrowed to the change since a revision that is
// later than the base.
type Since struct {
	// Revision is the commit that the head was also compared with.
	Revision string `json:"revision"`
	// Skipped says why the plan was not narrowed, when it was not. The plan
	// is then that of the whole change.
	Skipped string `json:"skipped,omitzero"`
	// WholeChange is what the change since the base selects, and Change
	// what the change since Revision selects. The plan runs what both
	// select.
	WholeChange Selected `json:"whole_change,omitzero"`
	Change      Selected `json:"change,omitzero"`
	// Files says what each file changed since Revision was taken to mean.
	Files []FileChange `json:"files,omitzero"`
}

// Selected counts what a plan selects.
type Selected struct {
	FullSuite bool `json:"full_suite,omitzero"`
	Packages  int  `json:"packages"`
	Tests     int  `json:"tests"`
}

func selected(p *Plan) Selected {
	return Selected{FullSuite: p.Full != nil, Packages: len(p.Packages), Tests: p.Stats.Tests()}
}

// Narrow returns the plan that runs only the tests that both plans select.
// Both plans have the same head: whole compares it with the base of the
// change, and since with a later revision at which the tests of the change
// passed.
//
// A test that since leaves out behaves as it did at that revision, where it
// passed. A test that whole leaves out behaves as it does at the base. So
// only a test in both plans can have a new result. A full-suite plan
// selects every test, so narrowing with one leaves the other plan.
func Narrow(whole, since *Plan) *Plan {
	out := *whole
	out.Since = &Since{Revision: since.Base, WholeChange: selected(whole), Change: selected(since), Files: since.Files}
	millis := whole.Stats.Millis + since.Stats.Millis
	switch {
	case since.Full != nil:
		// Nothing to narrow with: the plan of the whole change stands.
	case whole.Full != nil:
		out.Full = nil
		out.Packages = since.Packages
		out.Stats = since.Stats
	default:
		out.Packages = intersect(whole.Packages, since.Packages)
		out.Stats.SelectedPackages, out.Stats.WholePackages, out.Stats.WholeTests, out.Stats.SelectedTests = 0, 0, 0, 0
		for _, pkg := range out.Packages {
			out.Stats.SelectedPackages++
			if pkg.Whole {
				out.Stats.WholePackages++
				out.Stats.WholeTests += pkg.total
			}
			out.Stats.SelectedTests += len(pkg.Tests)
		}
	}
	out.Stats.Millis = millis
	return &out
}

// intersect returns what runs in the packages that both lists select.
func intersect(a, b []PackagePlan) []PackagePlan {
	other := make(map[string]PackagePlan, len(b))
	for _, pkg := range b {
		other[pkg.Package] = pkg
	}
	out := []PackagePlan{}
	for _, x := range a {
		y, ok := other[x.Package]
		switch {
		case !ok:
		case y.Whole:
			// Every test of y runs, so what x selects is in both.
			out = append(out, x)
		case x.Whole:
			out = append(out, y)
		default:
			if tests := intersectTests(x.Tests, y.Tests); len(tests) > 0 {
				x.Tests = tests
				out = append(out, x)
			}
		}
	}
	return out
}

// intersectTests returns the tests that both lists select. A name is a
// top-level test or "Runner/Method" for a suite method. A runner selects
// every method of its suite, so a runner in one list and some of its
// methods in the other leave those methods.
func intersectTests(a, b []TestSelection) []TestSelection {
	named := func(list []TestSelection) map[string]bool {
		names := make(map[string]bool, len(list))
		for _, t := range list {
			names[t.Name] = true
		}
		return names
	}
	inA, inB := named(a), named(b)
	var out []TestSelection
	keep := func(list []TestSelection, other map[string]bool) {
		for _, t := range list {
			runner, _, method := strings.Cut(t.Name, "/")
			if other[t.Name] || method && other[runner] {
				out = append(out, t)
			}
		}
	}
	keep(a, inB)
	keep(b, inA)
	slices.SortFunc(out, func(x, y TestSelection) int { return strings.Compare(x.Name, y.Name) })
	return slices.CompactFunc(out, func(x, y TestSelection) bool { return x.Name == y.Name })
}
