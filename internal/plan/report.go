//go:build go1.27

package plan

import (
	"fmt"
	"strings"
)

// Report is a plan written for a person, in the three parts of a GitHub
// check run. Summary and Text are Markdown.
type Report struct {
	Title   string `json:"title"`
	Summary string `json:"summary"`
	Text    string `json:"text"`
}

// reportLimit keeps each part inside the 65,535 characters that GitHub
// accepts for the summary and for the text of a check run.
const reportLimit = 60000

// Tests counts the top-level tests and suite methods that the plan runs.
func (s Stats) Tests() int { return s.WholeTests + s.SelectedTests }

func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// Report describes the plan: what it selects, the changed functions that no
// test depends on, and in the text what every changed file and declaration
// was taken to mean and what runs in each package.
func (p *Plan) Report() Report {
	s := p.Stats
	var r Report
	var sum strings.Builder
	switch {
	case p.Full != nil:
		r.Title = "gotia selected the full suite"
		fmt.Fprintf(&sum, "**Plan:** the full suite, because %s.\n", strings.TrimSuffix(p.Full.Reason, "."))
	case len(p.Packages) == 0:
		r.Title = "No test can observe this change"
		sum.WriteString("**Plan:** no test, because none depends on a file that changed.\n")
	default:
		r.Title = fmt.Sprintf("gotia selected %d of %s", s.Tests(), plural(s.TotalTests, "test"))
		fmt.Fprintf(&sum, "**Plan:** %d of %s: %d in full, and %s in the rest. That is %d of the %s in the suite.\n",
			s.SelectedPackages, plural(s.TestPackages, "test package"), s.WholePackages,
			plural(s.SelectedTests, "single test"), s.Tests(), plural(s.TotalTests, "test"))
	}
	if p.Since != nil {
		fmt.Fprintf(&sum, "\n**Incremental:** %s.\n", strings.TrimSuffix(p.Since.describe(), "."))
	}
	var untested []string
	for _, c := range p.Changed {
		if c.Coverage == "none" {
			untested = append(untested, fmt.Sprintf("- `%s.%s` (%s:%d)", c.Package, c.Name, c.File, c.Line))
		}
	}
	if len(untested) > 0 {
		fmt.Fprintf(&sum, "\n**No test depends on** %s:\n\n", plural(len(untested), "changed function"))
		writeRows(&sum, untested, reportLimit-sum.Len(), "- %d more not shown")
	}
	r.Summary = strings.TrimSpace(sum.String())

	// Each table gets a share of the limit, so that a long one does not
	// leave out the others.
	const share = reportLimit / 3
	var text strings.Builder
	if len(p.Files) > 0 {
		rows := make([]string, len(p.Files))
		for i, f := range p.Files {
			rows[i] = row("`"+f.Path+"`", f.Effect, f.Detail)
		}
		text.WriteString("### Changed files\n\n| File | Effect | Detail |\n|---|---|---|\n")
		writeRows(&text, rows, share/2, "\n%d more not shown.")
	}
	if p.Since != nil && len(p.Since.Files) > 0 {
		rows := make([]string, len(p.Since.Files))
		for i, f := range p.Since.Files {
			rows[i] = row("`"+f.Path+"`", f.Effect, f.Detail)
		}
		text.WriteString("\n### Files changed since the last passing run\n\n| File | Effect | Detail |\n|---|---|---|\n")
		writeRows(&text, rows, share/2, "\n%d more not shown.")
	}
	if len(p.Changed) > 0 {
		rows := make([]string, len(p.Changed))
		for i, c := range p.Changed {
			rows[i] = row(c.Kind+" `"+c.Package+"."+c.Name+"`", c.Change, fmt.Sprintf("%s:%d", c.File, c.Line), c.Coverage)
		}
		text.WriteString("\n### Changed declarations\n\n| Declaration | Change | Location | What runs it |\n|---|---|---|---|\n")
		writeRows(&text, rows, share, "\n%d more not shown.")
	}
	if len(p.Packages) > 0 {
		rows := make([]string, len(p.Packages))
		for i, pkg := range p.Packages {
			selection := plural(len(pkg.Tests), "test")
			if pkg.Whole {
				selection = "every test: " + pkg.Reason
			}
			rows[i] = row("`"+pkg.Package+"`", selection)
		}
		text.WriteString("\n### Selected tests\n\n| Package | Selection |\n|---|---|\n")
		writeRows(&text, rows, share, "\n%d more not shown.")
	}
	r.Text = strings.TrimSpace(text.String())
	return r
}

// row renders one row of a Markdown table.
func row(cells ...string) string {
	for i, c := range cells {
		cells[i] = strings.ReplaceAll(strings.ReplaceAll(c, "|", `\|`), "\n", " ")
	}
	return "| " + strings.Join(cells, " | ") + " |"
}

// writeRows writes the rows that fit in the budget of bytes, one per line,
// and then says how many it left out, with more as the format.
func writeRows(w *strings.Builder, rows []string, budget int, more string) {
	for i, r := range rows {
		if budget -= len(r) + 1; budget < 0 {
			fmt.Fprintf(w, more+"\n", len(rows)-i)
			return
		}
		w.WriteString(r + "\n")
	}
}
