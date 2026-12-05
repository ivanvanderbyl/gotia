//go:build go1.27

// Command gotia prints the `go test` arguments that run the tests a change
// can affect.
package main

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/ivanvanderbyl/gotia"
)

const usage = `Usage:
  gotia plan [flags] [packages]

    Prints one line of 'go test' arguments per invocation needed to run the
    tests the change can affect. Prints nothing when no test can observe it.

      gotia plan --base origin/main | xargs -r -L1 go test

    If the analysis fails, the plan is the full suite and the reason goes to
    standard error. Use --strict to exit with status 1 instead.

  gotia verify [flags] [packages]

    Checks the analysis against reality: runs each test of the packages on
    its own under coverage and reports every function the test executed
    that the analysis says it cannot reach. Exits with status 1 if there is
    one, because selection could then skip a test it should not.

  gotia explain [flags] file.go:line [packages]

    Says how well the tests exercise the function around that line: which
    tests depend on it, which arm of every branch each test takes, which way
    every condition goes, and whether a comparison was ever tried with its
    operands equal. With --mutate it also inverts each condition and reports
    the ones no test notices. The output is meant for a person or a model
    deciding which test to write next.

  gotia audit --plan plan.json [test-output.json]

    Compares a plan written by 'gotia plan --json' with the 'go test -json'
    output of a run of every test, read from the file or standard input, and
    lists the tests that failed but are not in the plan. Exits with status 1
    if there is one. Run it beside the full suite before relying on
    selection.

Run 'gotia plan -h', 'gotia verify -h', 'gotia explain -h' or 'gotia audit -h'
for the flags.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	switch os.Args[1] {
	case "plan":
		os.Exit(runPlan(os.Args[2:]))
	case "verify":
		os.Exit(runVerify(os.Args[2:]))
	case "audit":
		os.Exit(runAudit(os.Args[2:]))
	case "explain":
		os.Exit(runExplain(os.Args[2:]))
	case "help", "-h", "--help":
		fmt.Fprint(os.Stdout, usage)
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
}

func runPlan(args []string) (status int) {
	fs := flag.NewFlagSet("plan", flag.ContinueOnError)
	dir := fs.String("C", ".", "directory inside the checkout; the go command runs there")
	base := fs.String("base", "", "git revision to compare the working tree with")
	exact := fs.Bool("exact-base", false, "compare with --base itself instead of its merge base with HEAD")
	baseDir := fs.String("base-dir", "", "compare two directory trees: the base tree")
	headDir := fs.String("head-dir", "", "compare two directory trees: the head tree")
	config := fs.String("config", "", "config file (default: .gotia.json at the root of the tree)")
	cacheDir := fs.String("cache-dir", "", "fact cache directory (default: gotia inside GOCACHE)")
	noCache := fs.Bool("no-cache", false, "do not read or write the fact cache")
	tags := fs.String("tags", "", "build tags, as for go test -tags")
	jsonOut := fs.String("json", "", "also write the plan, with the reason for every selection, to this file")
	perPackage := fs.Bool("per-package", false, "one go test invocation per package, with exactly its tests")
	strict := fs.Bool("strict", false, "exit with status 1 when the analysis fails, instead of selecting the full suite")
	quiet := fs.Bool("q", false, "do not print the summary to standard error")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	patterns := fs.Args()
	if len(patterns) == 0 {
		patterns = []string{"./..."}
	}
	for _, pat := range patterns {
		// The patterns are printed as the full-suite plan, so a flag that
		// ended up among them must not reach go test.
		if strings.HasPrefix(pat, "-") {
			fmt.Fprintf(os.Stderr, "gotia: %q is not a package pattern; flags go before the patterns\n", pat)
			return 2
		}
	}

	// Nothing is written to standard output until the plan is complete, so
	// a reader never sees part of one.
	fail := func(err any) int {
		fmt.Fprintf(os.Stderr, "gotia: analysis failed: %v\n", err)
		if *strict {
			return 1
		}
		fmt.Fprintln(os.Stderr, "gotia: full suite")
		fmt.Println(strings.Join(patterns, " "))
		return 0
	}
	defer func() {
		if r := recover(); r != nil {
			status = fail(fmt.Sprintf("internal error: %v", r))
		}
	}()

	opts := gotia.Options{Dir: *dir, Base: *base, ExactBase: *exact, BaseDir: *baseDir, HeadDir: *headDir,
		Patterns: patterns, ConfigFile: *config, CacheDir: *cacheDir, NoCache: *noCache}
	if *tags != "" {
		opts.BuildFlags = []string{"-tags=" + *tags}
	}
	plan, err := gotia.BuildPlan(opts)
	if err != nil {
		return fail(err)
	}
	if *jsonOut != "" {
		data, err := json.Marshal(plan, json.Deterministic(true), jsontext.WithIndent("  "))
		if err == nil {
			err = os.WriteFile(*jsonOut, append(data, '\n'), 0o644)
		}
		if err != nil {
			return fail(err)
		}
	}
	if !*quiet {
		plan.Summary(os.Stderr)
	}
	for _, line := range plan.Lines(*perPackage) {
		fmt.Println(line)
	}
	return 0
}

func runVerify(args []string) int {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	dir := fs.String("C", ".", "directory inside the checkout; the go command runs there")
	cacheDir := fs.String("cache-dir", "", "fact cache directory (default: gotia inside GOCACHE)")
	tags := fs.String("tags", "", "build tags, as for go test -tags")
	timeout := fs.Duration("timeout", 2*time.Minute, "time limit for each test run")
	maxTests := fs.Int("max-tests", 0, "test runs per package, sampled evenly; 0 runs every test")
	jsonOut := fs.String("json", "", "write the report to this file")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	opts := gotia.VerifyOptions{Dir: *dir, Patterns: fs.Args(), CacheDir: *cacheDir, Timeout: *timeout, MaxTests: *maxTests, Log: os.Stderr}
	if *tags != "" {
		opts.BuildFlags = []string{"-tags=" + *tags}
	}
	rep, err := gotia.Verify(opts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "gotia: verify: %v\n", err)
		return 2
	}
	if *jsonOut != "" {
		data, err := json.Marshal(rep, json.Deterministic(true), jsontext.WithIndent("  "))
		if err == nil {
			err = os.WriteFile(*jsonOut, append(data, '\n'), 0o644)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "gotia: verify: %v\n", err)
			return 2
		}
	}
	for _, v := range rep.Violations {
		fmt.Printf("%s %s executed %s (%s:%d), which the analysis does not connect to it\n", v.Package, v.Test, v.Decl, v.File, v.Line)
	}
	fmt.Fprintf(os.Stderr, "gotia verify: %d packages, %d test runs (%d produced no profile), %d executed functions checked, %d violations\n",
		rep.Packages, rep.Runs, rep.Skipped, rep.Checked, len(rep.Violations))
	if len(rep.Violations) > 0 {
		return 1
	}
	return 0
}

func runExplain(args []string) int {
	fs := flag.NewFlagSet("explain", flag.ContinueOnError)
	dir := fs.String("C", ".", "directory inside the checkout; the go command runs there")
	cacheDir := fs.String("cache-dir", "", "fact cache directory (default: gotia inside GOCACHE)")
	tags := fs.String("tags", "", "build tags, as for go test -tags")
	timeout := fs.Duration("timeout", 2*time.Minute, "time limit for each test run")
	maxTests := fs.Int("max-tests", 50, "tests to run, the nearest to the function first; 0 runs every test that depends on it")
	maxPackages := fs.Int("max-packages", 3, "test binaries to build for those tests, the function's own package first; 0 builds all")
	mutate := fs.Bool("mutate", false, "invert each condition in turn and rerun the tests that evaluate it")
	asJSON := fs.Bool("json", false, "print the report as JSON")
	quiet := fs.Bool("q", false, "do not print progress to standard error")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() == 0 {
		fmt.Fprintln(os.Stderr, "gotia: explain needs a position such as pkg/fee/fee.go:42")
		return 2
	}
	file, lineText, ok := strings.Cut(fs.Arg(0), ":")
	line, err := strconv.Atoi(lineText)
	if !ok || err != nil || line < 1 {
		fmt.Fprintf(os.Stderr, "gotia: %q is not a position such as pkg/fee/fee.go:42\n", fs.Arg(0))
		return 2
	}
	opts := gotia.ExplainOptions{Dir: *dir, Patterns: fs.Args()[1:], CacheDir: *cacheDir, File: file, Line: line,
		Timeout: *timeout, MaxTests: *maxTests, MaxPackages: *maxPackages, Mutate: *mutate}
	if !*quiet {
		opts.Log = os.Stderr
	}
	if *tags != "" {
		opts.BuildFlags = []string{"-tags=" + *tags}
	}
	rep, err := gotia.Explain(opts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "gotia: explain: %v\n", err)
		return 2
	}
	if *asJSON {
		data, err := json.Marshal(rep, json.Deterministic(true), jsontext.WithIndent("  "))
		if err != nil {
			fmt.Fprintf(os.Stderr, "gotia: explain: %v\n", err)
			return 2
		}
		os.Stdout.Write(append(data, '\n'))
		return 0
	}
	rep.Write(os.Stdout)
	return 0
}

func runAudit(args []string) int {
	fs := flag.NewFlagSet("audit", flag.ContinueOnError)
	planFile := fs.String("plan", "", "plan written by 'gotia plan --json'")
	asJSON := fs.Bool("json", false, "print the report as JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *planFile == "" || fs.NArg() > 1 {
		fmt.Fprintln(os.Stderr, "gotia: usage: gotia audit --plan plan.json [test-output.json]")
		return 2
	}
	fail := func(err error) int {
		fmt.Fprintf(os.Stderr, "gotia: audit: %v\n", err)
		return 2
	}
	data, err := os.ReadFile(*planFile)
	if err != nil {
		return fail(err)
	}
	var plan gotia.Plan
	if err := json.Unmarshal(data, &plan); err != nil {
		return fail(fmt.Errorf("%s: %w", *planFile, err))
	}
	var events io.Reader = os.Stdin
	if fs.NArg() == 1 && fs.Arg(0) != "-" {
		f, err := os.Open(fs.Arg(0))
		if err != nil {
			return fail(err)
		}
		defer f.Close()
		events = f
	}
	rep, err := gotia.Audit(&plan, events)
	if err != nil {
		return fail(err)
	}
	if *asJSON {
		data, err := json.Marshal(rep, json.Deterministic(true), jsontext.WithIndent("  "))
		if err != nil {
			return fail(err)
		}
		os.Stdout.Write(append(data, '\n'))
	} else {
		for _, f := range rep.Omitted {
			fmt.Printf("%s failed in the full run and is not in the plan\n", f)
		}
	}
	fmt.Fprintf(os.Stderr, "gotia audit: %d tests, %d failures, %d of them not in the plan\n", rep.Tests, len(rep.Failed), len(rep.Omitted))
	if len(rep.Omitted) > 0 {
		return 1
	}
	return 0
}
