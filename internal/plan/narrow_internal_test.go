//go:build go1.27

package plan

import (
	"maps"
	"slices"
	"testing"
)

func TestNarrow(t *testing.T) {
	const everyTest = "*"
	type selection = map[string][]string
	tests := func(names ...string) []TestSelection {
		out := make([]TestSelection, len(names))
		for i, n := range names {
			out[i] = TestSelection{Name: n}
		}
		return out
	}
	planOf := func(sel selection) *Plan {
		p := &Plan{Packages: []PackagePlan{}}
		for _, pkg := range slices.Sorted(maps.Keys(sel)) {
			pp := PackagePlan{Package: pkg, total: 10}
			if slices.Equal(sel[pkg], []string{everyTest}) {
				pp.Whole = true
				p.Stats.WholePackages++
				p.Stats.WholeTests += pp.total
			} else {
				pp.Tests = tests(sel[pkg]...)
				p.Stats.SelectedTests += len(pp.Tests)
			}
			p.Packages = append(p.Packages, pp)
			p.Stats.SelectedPackages++
		}
		return p
	}
	fullSuite := func() *Plan { return &Plan{Full: &FullSuite{Reason: "go.work changed"}} }

	cases := []struct {
		name         string
		whole, since *Plan
		wantFull     bool
		want         selection
		wantTests    int
	}{
		{
			name:      "a test runs only when both changes select it",
			whole:     planOf(selection{"shop/fee": {"TestFee", "TestRate"}, "shop/cart": {"TestTotal"}}),
			since:     planOf(selection{"shop/fee": {"TestRate", "TestTier"}, "shop/tax": {"TestTax"}}),
			want:      selection{"shop/fee": {"TestRate"}},
			wantTests: 1,
		},
		{
			name:      "a package that one change runs in full keeps what the other selects in it",
			whole:     planOf(selection{"shop/fee": {everyTest}, "shop/cart": {"TestTotal"}, "shop/tax": {everyTest}}),
			since:     planOf(selection{"shop/fee": {"TestFee"}, "shop/cart": {everyTest}, "shop/tax": {everyTest}}),
			want:      selection{"shop/fee": {"TestFee"}, "shop/cart": {"TestTotal"}, "shop/tax": {everyTest}},
			wantTests: 12,
		},
		{
			name:  "a suite runner in one plan keeps only its methods that the other selects",
			whole: planOf(selection{"shop/suites": {"TestFirst", "TestSecond/TestTotal", "TestThird/TestA"}}),
			since: planOf(selection{"shop/suites": {"TestFirst/TestTotal", "TestFirst/TestFee", "TestSecond", "TestThird/TestB", "TestFirstly"}}),
			// TestThird runs different methods in each plan, and
			// TestFirstly only shares a prefix with TestFirst.
			want:      selection{"shop/suites": {"TestFirst/TestFee", "TestFirst/TestTotal", "TestSecond/TestTotal"}},
			wantTests: 3,
		},
		{
			name:      "a whole change that needs the full suite runs what the later change selects",
			whole:     fullSuite(),
			since:     planOf(selection{"shop/fee": {"TestFee"}}),
			want:      selection{"shop/fee": {"TestFee"}},
			wantTests: 1,
		},
		{
			name:      "a later change that needs the full suite leaves the plan of the whole change",
			whole:     planOf(selection{"shop/fee": {"TestFee"}, "shop/cart": {everyTest}}),
			since:     fullSuite(),
			want:      selection{"shop/fee": {"TestFee"}, "shop/cart": {everyTest}},
			wantTests: 11,
		},
		{
			name:     "two full suites stay the full suite",
			whole:    fullSuite(),
			since:    fullSuite(),
			wantFull: true,
			want:     selection{},
		},
		{
			name:  "changes that share no test run nothing",
			whole: planOf(selection{"shop/fee": {"TestFee"}}),
			since: planOf(selection{"shop/fee": {"TestRate"}, "shop/cart": {everyTest}}),
			want:  selection{},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Narrow(tc.whole, tc.since)

			if (got.Full != nil) != tc.wantFull {
				t.Fatalf("full suite = %v, want %v", got.Full != nil, tc.wantFull)
			}
			sel := selection{}
			for _, pkg := range got.Packages {
				if pkg.Whole {
					sel[pkg.Package] = []string{everyTest}
					continue
				}
				for _, test := range pkg.Tests {
					sel[pkg.Package] = append(sel[pkg.Package], test.Name)
				}
			}
			if !maps.EqualFunc(sel, tc.want, slices.Equal[[]string]) {
				t.Errorf("selected %v\nwant     %v", sel, tc.want)
			}
			if n := got.Stats.Tests(); n != tc.wantTests {
				t.Errorf("the stats count %d tests, want %d", n, tc.wantTests)
			}
			if got.Stats.SelectedPackages != len(tc.want) {
				t.Errorf("the stats count %d packages, want %d", got.Stats.SelectedPackages, len(tc.want))
			}
		})
	}
}
