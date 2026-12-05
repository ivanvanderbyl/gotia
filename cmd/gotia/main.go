//go:build go1.27

// Command gotia prints the `go test` arguments that run the tests a change
// can affect.
package main

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"flag"
	"fmt"
	"os"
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

Run 'gotia plan -h' or 'gotia verify -h' for the flags.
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
