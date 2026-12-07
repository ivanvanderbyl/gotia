//go:build go1.27

package plan_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ivanvanderbyl/gotia/internal/plan"
)

func TestUnplanned(t *testing.T) {
	shard := []string{"example.com/shop/fee", "example.com/shop/other", "example.com/shop/checkout"}
	partial := &plan.Plan{Packages: []plan.PackagePlan{
		{Package: "example.com/shop/checkout", Whole: true},
		{Package: "example.com/shop/fee", Tests: []plan.TestSelection{{Name: "TestFee"}}},
	}}
	if got, want := partial.Unplanned(shard), []string{"example.com/shop/other"}; !slices.Equal(got, want) {
		t.Errorf("partial plan: unplanned = %q, want %q", got, want)
	}
	// Every package runs under a full-suite plan, whose Packages is empty.
	full := &plan.Plan{Full: &plan.FullSuite{Reason: "go.work changed"}}
	if got := full.Unplanned(shard); len(got) != 0 {
		t.Errorf("full-suite plan: unplanned = %q, want none", got)
	}
}

// GitHub rejects a check run whose summary or text is longer than 65,535
// characters, so a large plan must leave rows out and say how many.
func TestReportStaysInsideTheCheckRunLimit(t *testing.T) {
	const n = 4000
	p := &plan.Plan{Stats: plan.Stats{TestPackages: n, SelectedPackages: n, SelectedTests: n, TotalTests: 2 * n}}
	for i := range n {
		pkg := fmt.Sprintf("example.com/shop/internal/package%04d", i)
		p.Packages = append(p.Packages, plan.PackagePlan{Package: pkg, Tests: []plan.TestSelection{{Name: "TestIt"}}})
		p.Files = append(p.Files, plan.FileChange{Path: fmt.Sprintf("internal/package%04d/code.go", i), Effect: plan.EffectDeclarations})
		p.Changed = append(p.Changed, plan.ChangedDecl{Package: pkg, Name: "Do", Kind: "func", Change: "modified",
			File: fmt.Sprintf("internal/package%04d/code.go", i), Line: 10, Coverage: "none"})
	}

	r := p.Report()

	const limit = 65535
	if len(r.Summary) > limit || len(r.Text) > limit {
		t.Fatalf("summary is %d characters and text %d; the limit is %d", len(r.Summary), len(r.Text), limit)
	}
	if want := "gotia selected 4000 of 8000 tests"; r.Title != want {
		t.Errorf("title = %q, want %q", r.Title, want)
	}
	for _, section := range []string{"### Changed files", "### Changed declarations", "### Selected tests"} {
		if !strings.Contains(r.Text, section) {
			t.Errorf("text has no %q section, so a long table took the room of the others", section)
		}
	}
	// The first row of each list is shown and the last is counted as left out.
	for part, text := range map[string]string{"summary": r.Summary, "text": r.Text} {
		if !strings.Contains(text, "package0000") || strings.Contains(text, "package3999") || !strings.Contains(text, "more not shown") {
			t.Errorf("%s does not show the first rows and count the rest", part)
		}
	}
}
