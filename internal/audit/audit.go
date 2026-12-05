//go:build go1.27

// Package audit compares a plan with what a run of every test did.
//
// It is the check to run before trusting selection in a repository: keep
// running the full suite, compute the plan beside it, and see whether a test
// that failed would have been left out.
package audit

import (
	"bufio"
	"bytes"
	"encoding/json/v2"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/ivanvanderbyl/gotia/internal/plan"
)

// Failure is a test that failed, or with Test empty a package that failed
// without a failing test, such as one that did not build.
type Failure struct {
	Package string `json:"package"`
	Test    string `json:"test,omitzero"`
}

func (f Failure) String() string {
	if f.Test == "" {
		return f.Package
	}
	return f.Package + " " + f.Test
}

// Report is the outcome of Run.
type Report struct {
	// Tests counts the tests the full run ran, and Failed its failures.
	Tests  int       `json:"tests"`
	Failed []Failure `json:"failed"`
	// Omitted are the failures the plan would not have run. A failure
	// listed here is either a test that fails whatever the change is, or
	// a test the analysis wrongly left out.
	Omitted []Failure `json:"omitted"`
}

// Run reads the output of `go test -json` for the whole suite and reports
// the failures that p does not select.
func Run(p *plan.Plan, events io.Reader) (*Report, error) {
	failed := map[Failure]bool{}
	pkgFailed := map[string]bool{}
	tests := map[Failure]bool{}
	sc := bufio.NewScanner(events)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	seen := false
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 || line[0] != '{' {
			continue // the go command prints some build errors as plain text
		}
		var ev struct{ Action, Package, Test string }
		if err := json.Unmarshal(line, &ev); err != nil {
			return nil, fmt.Errorf("test output: %w", err)
		}
		seen = true
		if ev.Test != "" && (ev.Action == "pass" || ev.Action == "fail" || ev.Action == "skip") && !strings.Contains(ev.Test, "/") {
			tests[Failure{ev.Package, ev.Test}] = true
		}
		if ev.Action != "fail" || ev.Package == "" {
			continue
		}
		if ev.Test == "" {
			pkgFailed[ev.Package] = true
		} else {
			failed[Failure{ev.Package, ev.Test}] = true
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if !seen {
		return nil, fmt.Errorf("no test events: the input must be the output of go test -json")
	}

	rep := &Report{Tests: len(tests), Failed: []Failure{}, Omitted: []Failure{}}
	for f := range failed {
		delete(pkgFailed, f.Package)
		// A parent fails because a subtest does; only the innermost name
		// says which test it was.
		inner := true
		for other := range failed {
			if other.Package == f.Package && strings.HasPrefix(other.Test, f.Test+"/") {
				inner = false
			}
		}
		if inner {
			rep.Failed = append(rep.Failed, f)
		}
	}
	for pkg := range pkgFailed {
		rep.Failed = append(rep.Failed, Failure{Package: pkg})
	}
	slices.SortFunc(rep.Failed, func(a, b Failure) int { return strings.Compare(a.String(), b.String()) })
	for _, f := range rep.Failed {
		if !selects(p, f) {
			rep.Omitted = append(rep.Omitted, f)
		}
	}
	return rep, nil
}

// selects reports whether running p runs the failing test.
func selects(p *plan.Plan, f Failure) bool {
	if p.Full != nil {
		return true
	}
	for _, pkg := range p.Packages {
		if pkg.Package != f.Package {
			continue
		}
		if pkg.Whole || f.Test == "" {
			return true
		}
		for _, t := range pkg.Tests {
			// A selected suite method runs its runner, and a selected
			// test runs its subtests.
			if t.Name == f.Test || strings.HasPrefix(f.Test, t.Name+"/") || strings.HasPrefix(t.Name, f.Test+"/") {
				return true
			}
		}
	}
	return false
}
