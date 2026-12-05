//go:build go1.27

// Package explain reports how well the tests exercise one function.
//
// The reference graph says which tests depend on the function. Those tests
// are then run one at a time against a copy of the function with probes
// written into it, supplied to the go command as an overlay, so the working
// tree is never touched. The probes record which arm of every decision each
// test took, which way every condition went and, for an ordering
// comparison, whether its operands were ever equal.
//
// Executing a branch is not the same as checking it. With Mutate set, every
// condition is inverted in turn, by an environment variable the probes
// read, and the tests that evaluate it are run again. A condition whose
// inversion no test notices is executed but not asserted.
package explain

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ivanvanderbyl/gotia/internal/index"
	"github.com/ivanvanderbyl/gotia/internal/plan"
)

// Options configure Run.
type Options struct {
	Dir        string
	Patterns   []string
	BuildFlags []string
	Cache      index.Cache
	// File and Line name a position inside the function.
	File string
	Line int
	// Timeout bounds each test run. Default: two minutes.
	Timeout time.Duration
	// MaxTests bounds the number of tests run, and MaxPackages the number
	// of test binaries built for them. 0 means no bound.
	MaxTests    int
	MaxPackages int
	// Mutate also inverts each condition and reruns the tests that
	// evaluate it.
	Mutate bool
	Log    io.Writer
}

// Report is what the tests were observed to do with one function.
type Report struct {
	Package  string `json:"package"`
	Function string `json:"function"`
	File     string `json:"file"`
	Line     int    `json:"line"`
	End      int    `json:"end_line"`
	// Tests are the tests that depend on the function.
	Tests []Test `json:"tests"`
	// Called lists the tests that executed the function.
	Called     []string    `json:"called_by"`
	Decisions  []Decision  `json:"decisions"`
	Conditions []Condition `json:"conditions"`
	// Gaps are the findings, one sentence each, in source order.
	Gaps []Gap `json:"gaps"`
	// Limits says what the report does not show.
	Limits []string `json:"limits"`
}

// Test is one test that depends on the function.
type Test struct {
	Name    string `json:"name"`
	Package string `json:"package"`
	// Status is "pass", "fail", "timeout", "no tests ran" or "not run".
	Status string `json:"status"`
	// Executed reports that the test ran the function.
	Executed bool `json:"executed_function"`
	// Why is the chain of references from the test to the function.
	Why []string `json:"why,omitzero"`
}

// Decision is a statement that chooses between arms.
type Decision struct {
	Line   int    `json:"line"`
	Kind   string `json:"kind"`
	Source string `json:"source"`
	Arms   []Arm  `json:"arms"`
}

// Arm is one way a decision can go.
type Arm struct {
	Line  int    `json:"line"`
	Label string `json:"label"`
	// Tests are the tests that took the arm.
	Tests []string `json:"tests"`
}

// Condition is one operand of the && and || operators of a decision.
type Condition struct {
	Line int    `json:"line"`
	Expr string `json:"expression"`
	// In is the source of the decision the condition belongs to.
	In string `json:"in"`
	// True and False are the tests that saw each outcome.
	True  []string `json:"true"`
	False []string `json:"false"`
	// Ordering is set for <, <=, > and >=.
	Ordering *Ordering `json:"ordering,omitzero"`
	// Mutations are set when Options.Mutate is.
	Mutations []Mutation `json:"mutations,omitzero"`
}

// Ordering is how the operands of a comparison were seen to relate.
type Ordering struct {
	Left    string   `json:"left"`
	Op      string   `json:"operator"`
	Right   string   `json:"right"`
	Less    []string `json:"less"`
	Equal   []string `json:"equal"`
	Greater []string `json:"greater"`
}

// Mutation is the outcome of running the tests against a changed condition.
type Mutation struct {
	// Change is "negated" or, for a comparison, the operator it became.
	Change string `json:"change"`
	// Killed reports that a test failed, which means the tests assert what
	// the condition decides.
	Killed bool `json:"killed"`
	// By are the tests that failed, when they could be told apart.
	By []string `json:"killed_by,omitzero"`
	// Ran is the number of tests run against the mutation.
	Ran int `json:"tests_run"`
}

// Gap is one finding.
type Gap struct {
	Line int    `json:"line"`
	Kind string `json:"kind"`
	Text string `json:"text"`
}

// Kinds of gap.
const (
	GapUntested   = "untested"
	GapArm        = "branch-not-taken"
	GapCondition  = "condition-outcome-missing"
	GapBoundary   = "boundary-not-exercised"
	GapUnasserted = "not-asserted"
	GapFailing    = "failing-test"
)

type testRun struct {
	plan.TestRun
	display  string
	status   string
	duration time.Duration
	outcomes map[int]bool
	exe      string
}

// Run reports how the tests exercise the function around opts.File:Line.
func Run(opts Options) (*Report, error) {
	if opts.Timeout == 0 {
		opts.Timeout = 2 * time.Minute
	}
	if opts.Log == nil {
		opts.Log = io.Discard
	}
	target, err := plan.Locate(plan.Options{Dir: opts.Dir, Patterns: opts.Patterns, BuildFlags: opts.BuildFlags, Cache: opts.Cache}, opts.File, opts.Line)
	if err != nil {
		return nil, err
	}
	src, err := os.ReadFile(target.File)
	if err != nil {
		return nil, err
	}
	in, err := instrument(target.File, src, opts.Line)
	if err != nil {
		return nil, err
	}

	rel := target.File
	if r, err := filepath.Rel(opts.Dir, target.File); err == nil && !strings.HasPrefix(r, "..") {
		rel = r
	}
	rep := &Report{Package: target.Package, Function: target.Name, File: filepath.ToSlash(rel), Line: target.Line, End: target.End,
		Tests: []Test{}, Called: []string{}, Gaps: []Gap{}}

	// The function's own package first, then the tests with the shortest
	// chain of references to it: those are the ones most likely to be about
	// the function.
	runs := make([]*testRun, len(target.Runs))
	nearest := map[string]int{}
	for i, r := range target.Runs {
		display := r.Name
		if r.Package != target.Package {
			display = r.Package + "." + r.Name
		}
		runs[i] = &testRun{TestRun: r, display: display, status: "not run"}
		distance := len(r.Why)
		if distance == 0 {
			distance = 1 << 20 // selected with its whole package
		}
		if r.Package == target.Package {
			distance = -1
		}
		if d, ok := nearest[r.Package]; !ok || distance < d {
			nearest[r.Package] = distance
		}
	}
	slices.SortStableFunc(runs, func(a, b *testRun) int {
		if c := nearest[a.Package] - nearest[b.Package]; c != 0 {
			return c
		}
		if c := strings.Compare(a.Package, b.Package); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})

	tmp, err := os.MkdirTemp("", "gotia-explain-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	x := &executor{opts: opts, tmp: tmp, target: target, in: in, exes: map[string]string{}}
	var ran []*testRun
	for _, r := range runs {
		if opts.MaxTests > 0 && len(ran) >= opts.MaxTests {
			break
		}
		if _, built := x.exes[r.Package]; !built {
			if opts.MaxPackages > 0 && len(x.exes) >= opts.MaxPackages {
				break
			}
			fmt.Fprintf(opts.Log, "gotia explain: building the tests of %s with probes\n", r.Package)
			if err := x.build(r.Package); err != nil {
				return nil, err
			}
		}
		x.observe(r)
		ran = append(ran, r)
		fmt.Fprintf(opts.Log, "gotia explain: %s: %s\n", r.display, r.status)
	}
	fill(rep, in, ran)
	if opts.Mutate {
		x.mutate(rep, ran)
	}

	for _, r := range runs {
		executed := r.outcomes[0]
		rep.Tests = append(rep.Tests, Test{Name: r.Name, Package: r.Package, Status: r.status, Executed: executed, Why: r.Why})
	}
	findGaps(rep, in, runs)
	rep.Limits = limits(in, len(runs)-len(ran), opts.Mutate)
	return rep, nil
}

type executor struct {
	opts   Options
	tmp    string
	target *plan.Target
	in     *instrumented
	// exes are the test binaries built so far, by package.
	exes    map[string]string
	overlay string
}

var errorPosition = regexp.MustCompile(`([^\s:]+\.go):(\d+):\d+`)

// build compiles the test binary of a package with the probes in place.
// When the compiler rejects a probe in the first binary, the probes on that
// line are reduced and the build starts again.
func (x *executor) build(pkg string) error {
	probed := filepath.Join(x.tmp, "probed.go")
	if x.overlay == "" {
		support := filepath.Join(x.tmp, "support.go")
		supportName := filepath.Join(x.target.PackageDir, "gotia_probes_generated.go")
		if _, err := os.Stat(supportName); err == nil {
			return fmt.Errorf("%s already exists", supportName)
		}
		data, err := json.Marshal(map[string]map[string]string{"Replace": {x.target.File: probed, supportName: support}})
		if err != nil {
			return err
		}
		x.overlay = filepath.Join(x.tmp, "overlay.json")
		if err := os.WriteFile(x.overlay, data, 0o644); err != nil {
			return err
		}
		if err := os.WriteFile(support, x.in.support(x.target.PackageName), 0o644); err != nil {
			return err
		}
		if err := os.WriteFile(probed, x.in.source(), 0o644); err != nil {
			return err
		}
	}
	exe := filepath.Join(x.tmp, fmt.Sprintf("t%d.test", len(x.exes)))
	for attempt := 0; ; attempt++ {
		args := slices.Concat([]string{"test", "-c", "-overlay=" + x.overlay, "-o", exe}, x.opts.BuildFlags, []string{pkg})
		cmd := exec.Command("go", args...)
		cmd.Dir = x.opts.Dir
		out, err := cmd.CombinedOutput()
		if err == nil {
			x.exes[pkg] = exe
			return nil
		}
		lines := map[int]bool{}
		for _, m := range errorPosition.FindAllSubmatch(out, -1) {
			if base := filepath.Base(string(m[1])); base == filepath.Base(x.target.File) || base == "probed.go" {
				n, _ := strconv.Atoi(string(m[2]))
				lines[n] = true
			}
		}
		// Binaries already built hold the probes as they were, so only the
		// first build may change them.
		if len(x.exes) > 0 || attempt >= 8 || !x.in.lower(lines) {
			return fmt.Errorf("build %s with probes: %w: %s", pkg, err, lastLines(string(out), 8))
		}
		fmt.Fprintf(x.opts.Log, "gotia explain: the compiler rejected probes on %d lines; building again with fewer\n", len(lines))
		if err := os.WriteFile(probed, x.in.source(), 0o644); err != nil {
			return err
		}
	}
}

// exec runs tests of one binary and reports the status, the output and the
// time taken.
func (x *executor) exec(exe, dir, pattern string, timeout time.Duration, env ...string) (string, []byte, time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-test.run="+pattern, "-test.count=1")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	cmd.WaitDelay = 5 * time.Second
	start := time.Now()
	out, err := cmd.CombinedOutput()
	took := time.Since(start)
	switch {
	case ctx.Err() != nil:
		return "timeout", out, took
	case err != nil:
		return "fail", out, took
	case bytes.Contains(out, []byte("no tests to run")):
		return "no tests ran", out, took
	}
	return "pass", out, took
}

// observe runs one test and records the probe outcomes it produced.
func (x *executor) observe(r *testRun) {
	r.exe = x.exes[r.Package]
	if _, err := os.Stat(r.exe); err != nil {
		r.status = "no tests ran" // the package has no test files after all
		return
	}
	out := filepath.Join(x.tmp, "outcomes")
	os.Remove(out)
	r.status, _, r.duration = x.exec(r.exe, r.Dir, plan.RunPattern([]string{r.Name}), x.opts.Timeout, "GOTIA_PROBE_OUT="+out, "GOTIA_MUTATE=")
	r.outcomes = map[int]bool{}
	f, err := os.Open(out)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if n, err := strconv.Atoi(sc.Text()); err == nil {
			r.outcomes[n] = true
		}
	}
}

// fill turns the recorded outcomes into decisions and conditions.
func fill(rep *Report, in *instrumented, runs []*testRun) {
	saw := func(p *probe, outcome int) []string {
		names := []string{}
		for _, r := range runs {
			if r.outcomes[p.id*outcomeSlots+outcome] {
				names = append(names, r.display)
			}
		}
		return names
	}
	rep.Called = saw(in.probes[0], 0)
	decisions := make([]*Decision, len(in.decisions))
	for i, d := range in.decisions {
		decisions[i] = &Decision{Line: d.line, Kind: d.kind, Source: d.source, Arms: []Arm{}}
	}
	rep.Conditions = []Condition{}
	for _, p := range in.probes {
		switch {
		case p.kind == kindArm:
			d := decisions[p.decision]
			d.Arms = append(d.Arms, Arm{Line: p.line, Label: p.label, Tests: saw(p, 0)})
		case (p.kind == kindCondition || p.kind == kindComparison) && p.level > 0:
			c := Condition{Line: p.line, Expr: p.expr, In: in.decisions[p.decision].source, True: saw(p, outcomeTrue), False: saw(p, outcomeFalse)}
			if p.kind == kindComparison && p.level == 2 {
				c.Ordering = &Ordering{Left: p.left, Op: p.op, Right: p.right,
					Less: saw(p, outcomeLess), Equal: saw(p, outcomeEqual), Greater: saw(p, outcomeGreater)}
			}
			rep.Conditions = append(rep.Conditions, c)
		}
	}
	rep.Decisions = []Decision{}
	for _, d := range decisions {
		if len(d.Arms) > 0 {
			rep.Decisions = append(rep.Decisions, *d)
		}
	}
}

var failLine = regexp.MustCompile(`(?m)^\s*--- FAIL: (\S+)`)

// mutate changes one condition at a time and reruns the passing tests that
// evaluated it.
func (x *executor) mutate(rep *Report, runs []*testRun) {
	ci := 0
	for _, p := range x.in.probes {
		if (p.kind != kindCondition && p.kind != kindComparison) || p.level == 0 {
			continue
		}
		c := &rep.Conditions[ci]
		ci++
		var tests []*testRun
		for _, r := range runs {
			if r.status == "pass" && (r.outcomes[p.id*outcomeSlots+outcomeTrue] || r.outcomes[p.id*outcomeSlots+outcomeFalse]) {
				tests = append(tests, r)
			}
		}
		if len(tests) == 0 {
			continue
		}
		type mutant struct{ change, env string }
		mutants := []mutant{{"negated", "n"}}
		if c.Ordering != nil && len(c.Ordering.Equal) > 0 {
			// Only a test that saw the operands equal can tell the two
			// operators apart.
			boundary := map[string]string{"<": "<=", "<=": "<", ">": ">=", ">=": ">"}[p.op]
			mutants = append(mutants, mutant{"operator changed to " + boundary, "b"})
		}
		for _, m := range mutants {
			res := Mutation{Change: m.change, Ran: len(tests)}
			var pkgs []string
			for _, r := range tests {
				if !slices.Contains(pkgs, r.Package) {
					pkgs = append(pkgs, r.Package)
				}
			}
			for _, pkg := range pkgs {
				var names []string
				var exe, dir string
				var baseline time.Duration
				for _, r := range tests {
					if r.Package == pkg {
						names = append(names, r.Name)
						exe, dir = r.exe, r.Dir
						baseline += r.duration
					}
				}
				status, out, _ := x.exec(exe, dir, plan.RunPattern(names), 3*baseline+10*time.Second, "GOTIA_PROBE_OUT=", "GOTIA_MUTATE="+m.env+strconv.Itoa(p.id))
				if status == "pass" || status == "no tests ran" {
					continue
				}
				res.Killed = true
				for _, f := range failLine.FindAllSubmatch(out, -1) {
					for _, r := range tests {
						if r.Package == pkg && r.Name == string(f[1]) && !slices.Contains(res.By, r.display) {
							res.By = append(res.By, r.display)
						}
					}
				}
				if len(res.By) == 0 {
					res.By = []string{fmt.Sprintf("a %s in %s", map[string]string{"timeout": "timeout", "fail": "crash"}[status], pkg)}
				}
				break
			}
			c.Mutations = append(c.Mutations, res)
			fmt.Fprintf(x.opts.Log, "gotia explain: %s:%d %s %s: killed=%v\n", filepath.Base(x.target.File), p.line, p.expr, m.change, res.Killed)
		}
	}
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
