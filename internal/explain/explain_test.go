//go:build go1.27

package explain_test

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ivanvanderbyl/gotia/internal/explain"
)

// feeSource has gaps the tests below leave on purpose: nothing charges a
// non-positive amount, a VIP or silver, nothing sits on either limit, and
// nothing looks at the audit counter.
const feeSource = `package fee

type Kind string

type Flag bool

var audited int

func Charge(amount, limit int, kind Kind, vip Flag) int {
	if amount <= 0 {
		return 0
	}
	fee := 5
	if amount > limit && !vip {
		fee += 10
	}
	switch kind {
	case "gold":
		fee -= 2
	case "silver":
		fee -= 1
	}
	if amount > 1000 {
		audited++
	}
	return fee
}

type Num interface{ ~int | ~float64 }

// Tricky is written to be awkward to put probes into.
func Tricky[T Num](xs []T, lim T, f Flag, v any, ch chan int) (n int) {
	check := func(x T) bool { return x > lim || x == 0 }
	for i := 0; i < len(xs) &&
		xs[i] >=
			0; i++ {
		switch { case check(xs[i]): n += 2; case bool(f) && xs[i] < lim: n++ }
		if xs[i] == lim { n += 10 } else if !f { n += 100 } else { n += 1000 }
	}
	switch v.(type) { case int: n++; case string: n-- }
	select {
	case x := <-ch:
		n += x
	default:
	}
	var ok Flag = f || n > 5
	if ok {
		n++
	}
	const debug = false
	if debug {
		n = -1
	}
	return n
}
`

var fixture = map[string]string{
	"go.mod":     "module fix\n\ngo 1.27\n",
	"fee/fee.go": feeSource,
	"fee/fee_test.go": `package fee

import "testing"

func TestSmall(t *testing.T) {
	if got := Charge(10, 100, "gold", false); got != 3 {
		t.Fatal(got)
	}
}

func TestLarge(t *testing.T) {
	if got := Charge(200, 100, "", false); got != 15 {
		t.Fatal(got)
	}
}

func TestHuge(t *testing.T) {
	if got := Charge(2000, 100, "", false); got != 15 {
		t.Fatal(got)
	}
}

func TestTricky(t *testing.T) {
	ch := make(chan int, 1)
	ch <- 7
	if got := Tricky([]int{3, 5, 0, 9, -1, 4}, 5, false, 1, ch); got != 323 {
		t.Fatal(got)
	}
	if got := Tricky([]float64{1.5, 2}, 2, true, "s", nil); got != 1011 {
		t.Fatal(got)
	}
}
`,
	"api/api.go": "package api\n\nimport \"fix/fee\"\n\nfunc Preview(amount int) int { return fee.Charge(amount, 60, \"silver\", false) }\n",
	"api/api_test.go": `package api

import "testing"

func TestPreview(t *testing.T) {
	if got := Preview(60); got != 4 {
		t.Fatal(got)
	}
}
`,
}

func write(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range fixture {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// line returns the line of feeSource that holds text.
func line(t *testing.T, text string) int {
	t.Helper()
	before, _, ok := strings.Cut(feeSource, text)
	if !ok {
		t.Fatalf("fixture has no %q", text)
	}
	return strings.Count(before, "\n") + 1
}

func gaps(rep *explain.Report) []string {
	out := []string{}
	for _, g := range rep.Gaps {
		out = append(out, fmt.Sprintf("%d %s", g.Line, g.Kind))
	}
	slices.Sort(out)
	return out
}

func TestGapsOfOwnPackageTests(t *testing.T) {
	dir := write(t)
	rep, err := explain.Run(explain.Options{Dir: dir, File: "fee/fee.go", Line: line(t, "fee := 5"), MaxPackages: 1, Mutate: true})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Function != "Charge" {
		t.Fatalf("function = %s", rep.Function)
	}
	if want := []string{"TestHuge", "TestLarge", "TestSmall"}; !slices.Equal(rep.Called, want) {
		t.Errorf("called by %v, want %v", rep.Called, want)
	}
	want := []string{
		fmt.Sprintf("%d %s", line(t, "if amount <= 0"), explain.GapArm),
		fmt.Sprintf("%d %s", line(t, "if amount <= 0"), explain.GapBoundary),
		fmt.Sprintf("%d %s", line(t, "if amount > limit"), explain.GapBoundary),
		fmt.Sprintf("%d %s", line(t, "if amount > limit"), explain.GapCondition), // vip is never true
		fmt.Sprintf("%d %s", line(t, `case "silver"`), explain.GapArm),
		fmt.Sprintf("%d %s", line(t, "if amount > 1000"), explain.GapBoundary),
		fmt.Sprintf("%d %s", line(t, "if amount > 1000"), explain.GapUnasserted),
	}
	slices.Sort(want)
	if got := gaps(rep); !slices.Equal(got, want) {
		t.Errorf("gaps:\n got %v\nwant %v", got, want)
	}

	var limit *explain.Condition
	for i, c := range rep.Conditions {
		if c.Expr == "amount > limit" {
			limit = &rep.Conditions[i]
		}
	}
	if limit == nil || limit.Ordering == nil {
		t.Fatalf("no ordering for amount > limit: %+v", rep.Conditions)
	}
	if o := limit.Ordering; !slices.Equal(o.Less, []string{"TestSmall"}) || !slices.Equal(o.Greater, []string{"TestHuge", "TestLarge"}) || len(o.Equal) != 0 {
		t.Errorf("ordering of amount > limit: less %v, equal %v, greater %v", o.Less, o.Equal, o.Greater)
	}
	if len(limit.Mutations) != 1 || !limit.Mutations[0].Killed {
		t.Errorf("mutations of amount > limit: %+v", limit.Mutations)
	}
	for _, g := range rep.Gaps {
		if g.Kind == explain.GapBoundary && g.Line == line(t, "if amount > limit") && !strings.Contains(g.Text, "amount == limit") {
			t.Errorf("boundary finding does not name the boundary: %s", g.Text)
		}
	}
	for _, test := range rep.Tests {
		if test.Package == "fix/api" && test.Status != "not run" {
			t.Errorf("%s ran despite MaxPackages: %s", test.Name, test.Status)
		}
	}
}

func TestOtherPackagesCloseGaps(t *testing.T) {
	dir := write(t)
	rep, err := explain.Run(explain.Options{Dir: dir, File: "fee/fee.go", Line: line(t, "fee := 5")})
	if err != nil {
		t.Fatal(err)
	}
	// Preview charges silver exactly at its limit.
	want := []string{
		fmt.Sprintf("%d %s", line(t, "if amount <= 0"), explain.GapArm),
		fmt.Sprintf("%d %s", line(t, "if amount <= 0"), explain.GapBoundary),
		fmt.Sprintf("%d %s", line(t, "if amount > limit"), explain.GapCondition),
		fmt.Sprintf("%d %s", line(t, "if amount > 1000"), explain.GapBoundary),
	}
	slices.Sort(want)
	if got := gaps(rep); !slices.Equal(got, want) {
		t.Errorf("gaps:\n got %v\nwant %v", got, want)
	}
	for _, d := range rep.Decisions {
		for _, a := range d.Arms {
			if a.Label == `case "silver"` && !slices.Equal(a.Tests, []string{"fix/api.TestPreview"}) {
				t.Errorf("silver taken by %v", a.Tests)
			}
		}
	}
}

func TestProbesKeepBehaviour(t *testing.T) {
	dir := write(t)
	rep, err := explain.Run(explain.Options{Dir: dir, File: "fee/fee.go", Line: line(t, "check := func"), Mutate: true})
	if err != nil {
		t.Fatal(err)
	}
	// TestTricky asserts values computed without probes.
	if len(rep.Tests) != 1 || rep.Tests[0].Name != "TestTricky" || rep.Tests[0].Status != "pass" || !rep.Tests[0].Executed {
		t.Fatalf("tests: %+v", rep.Tests)
	}
	for _, l := range rep.Limits {
		if strings.Contains(l, "compiler") {
			t.Errorf("a probe was dropped: %s", l)
		}
	}
	// One condition per operand: two in the loop header, two in check,
	// three in the switch, two in the if chain, two in ok's initialiser and
	// one each for ok and debug.
	if len(rep.Conditions) != 13 {
		var exprs []string
		for _, c := range rep.Conditions {
			exprs = append(exprs, c.Expr)
		}
		t.Errorf("%d conditions: %q", len(rep.Conditions), exprs)
	}
	for _, c := range rep.Conditions {
		if c.Expr == "xs[i] >= 0" {
			if o := c.Ordering; o == nil || len(o.Less) != 1 || len(o.Equal) != 1 || len(o.Greater) != 1 {
				t.Errorf("ordering of %s: %+v", c.Expr, o)
			}
			// Inverting it ends the loop at once, which changes the sum.
			if len(c.Mutations) == 0 || !c.Mutations[0].Killed {
				t.Errorf("mutations of %s: %+v", c.Expr, c.Mutations)
			}
		}
	}
}

func TestUntestedFunction(t *testing.T) {
	dir := write(t)
	if err := os.WriteFile(filepath.Join(dir, "fee", "spare.go"), []byte("package fee\n\nfunc Spare(x int) int {\n\tif x > 1 {\n\t\treturn 1\n\t}\n\treturn 0\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rep, err := explain.Run(explain.Options{Dir: dir, File: "fee/spare.go", Line: 4})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Tests) != 0 || len(rep.Gaps) != 1 || rep.Gaps[0].Kind != explain.GapUntested {
		t.Errorf("tests %v, gaps %+v", rep.Tests, rep.Gaps)
	}
}
