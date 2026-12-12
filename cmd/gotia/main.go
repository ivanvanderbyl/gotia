//go:build go1.27

// Command gotia runs the tests a change can affect, or prints the `go test`
// arguments that run them.
package main

import (
	"bufio"
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ivanvanderbyl/gotia"
)

const usage = `Usage:
  gotia test [flags] [packages] [-- go test flags]

    Runs the tests the change can affect: plans the change as 'gotia plan'
    does and with the same flags, then runs 'go test' once for each line of
    the plan. Runs nothing when no test can observe the change. Exits with
    status 1 if a 'go test' invocation fails.

      gotia test --base origin/main
      gotia test --base origin/main -- -race -count=1

  gotia plan [flags] [packages]

    Prints one line of 'go test' arguments per invocation needed to run the
    tests the change can affect. Prints nothing when no test can observe it.

      gotia plan --base origin/main | xargs -r -L1 go test

    If the analysis fails, the plan is the full suite and the reason goes to
    standard error. Use --strict to exit with status 1 instead.

    With --since REV, a revision at which the tests passed, such as the
    commit of the last passing CI run, the plan leaves out the tests that
    the change since REV cannot affect.

      gotia plan --base origin/main --since "$LAST_PASSING_COMMIT"

    With --candidates FILE it also writes the packages to split across
    shards, one import path per line, for 'depot tests split'.

    With --github-output FILE it also appends the step outputs 'run' and
    'full-suite' to the file, which a workflow names in GITHUB_OUTPUT. With
    --shards N as well, it appends 'shard-count', 'shard-matrix' and
    'matrix', a job matrix with the 'go test' arguments of each shard.

  gotia shard --plan plan.json [--packages FILE] [--strict] [command...]

    Prints the 'go test' arguments of the part of a plan written by
    'gotia plan --json' that runs in the packages of one shard, read one per
    line from the file or standard input. With a command, such as
    'go test -json', runs it once for each line instead. With --strict, it
    fails when a package of the shard is not in the plan.

  gotia report --plan plan.json [--json]

    Describes a plan written by 'gotia plan --json' in Markdown, for a job
    summary. With --json, prints the title, summary and text of a GitHub
    check run instead.

  gotia verify [flags] [packages]

    Checks the analysis against reality: runs each test of the packages on
    its own under coverage and reports every function the test executed
    that the analysis says it cannot reach. Exits with status 1 if there is
    one, because selection could then skip a test it should not.

  gotia redundant [flags] [packages]

    Compare individual test cases for overlapping behaviour and assertions.
    --base limits the packages to those selected by the change. --mutate
    compares the regressions each case detects. This is advisory only.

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

      go test -json ./... | gotia audit --plan plan.json

  gotia config <verb> [flags] [paths]

    Edits .gotia.json, which says what a change to a file that is not Go
    source means.

      ignore PATH...                  no test reads these files
      full PATH...                    a change to these files runs every test
      map --packages PKG,... PATH...  the tests of these packages read these files
      remove PATH...                  take these files out of every rule
      list                            print the rules

    A path is relative to the current directory and matches only that file
    or directory. An argument with *, ? or [ is a pattern, relative to the
    root of the repository. Quote it so that the shell does not expand it.

      gotia config ignore docs/ README.md
      gotia config map --packages example.com/shop/internal/testdb migrations/

Run 'gotia <command> -h' for the flags of a command.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	switch os.Args[1] {
	case "test":
		os.Exit(runTest(os.Args[2:]))
	case "plan":
		os.Exit(runPlan(os.Args[2:]))
	case "shard":
		os.Exit(runShard(os.Args[2:]))
	case "report":
		os.Exit(runReport(os.Args[2:]))
	case "verify":
		os.Exit(runVerify(os.Args[2:]))
	case "audit":
		os.Exit(runAudit(os.Args[2:]))
	case "redundant":
		os.Exit(runRedundant(os.Args[2:]))
	case "explain":
		os.Exit(runExplain(os.Args[2:]))
	case "config":
		os.Exit(runConfig(os.Args[2:]))
	case "help", "-h", "--help":
		fmt.Fprint(os.Stdout, usage)
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
}

func runPlan(args []string) int {
	p, status := planLines("plan", args)
	if p == nil {
		return status
	}
	// Nothing is written to standard output until the plan is complete, so
	// a reader never sees part of one.
	for _, line := range p.lines {
		fmt.Println(line)
	}
	return 0
}

func runTest(args []string) int {
	var testFlags []string
	if i := slices.Index(args, "--"); i >= 0 {
		args, testFlags = args[:i], args[i+1:]
	}
	for _, arg := range testFlags {
		if !strings.HasPrefix(arg, "-") {
			continue
		}
		switch name, _, _ := strings.Cut(strings.TrimLeft(arg, "-"), "="); name {
		case "run":
			// The plan's own -run would replace it on some invocations and
			// not on others.
			fmt.Fprintln(os.Stderr, "gotia: -run cannot follow --: the plan chooses the tests of every invocation")
			return 2
		case "tags":
			fmt.Fprintln(os.Stderr, "gotia: pass --tags before --, so that the analysis and go test use the same build tags")
			return 2
		}
	}
	p, status := planLines("test", args)
	if p == nil {
		return status
	}
	command := slices.Concat([]string{"go", "test"}, p.buildFlags, testFlags)
	status, err := runLines(command, p.lines, p.dir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "gotia: test: %v\n", err)
		return 2
	}
	return status
}

// planned is what the plan and test commands work out before one prints
// and the other runs.
type planned struct {
	lines      []string // the go test arguments of each invocation
	dir        string   // where the go command runs
	buildFlags []string
}

// planLines parses the flags that the plan and test commands share and
// plans the change. It returns nil and the exit status when there is
// nothing for the command to print or run.
func planLines(name string, args []string) (p *planned, status int) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	dir := fs.String("C", ".", "directory inside the checkout; the go command runs there")
	base := fs.String("base", "", "git revision to compare the working tree with")
	exact := fs.Bool("exact-base", false, "compare with --base itself instead of its merge base with HEAD")
	since := fs.String("since", "", "a later revision than --base at which the tests passed, such as the commit of the\nlast passing CI run: select only the tests that the change since then can also affect")
	baseDir := fs.String("base-dir", "", "compare two directory trees: the base tree")
	headDir := fs.String("head-dir", "", "compare two directory trees: the head tree")
	config := fs.String("config", "", "config file (default: .gotia.json at the root of the tree)")
	cacheDir := fs.String("cache-dir", "", "fact cache directory (default: gotia inside GOCACHE)")
	noCache := fs.Bool("no-cache", false, "do not read or write the fact cache")
	tags := fs.String("tags", "", "build tags, as for go test -tags")
	jsonOut := fs.String("json", "", "also write the plan, with the reason for every selection, to this file")
	candidates := fs.String("candidates", "", "also write the packages to split across shards to this file, one per line;\nwith --json, a failed analysis then writes a full-suite plan")
	githubOutput := fs.String("github-output", "", "also append the step outputs run and full-suite to this file, which a workflow\nnames in GITHUB_OUTPUT; a failed analysis then writes them for the full suite")
	shards := fs.Int("shards", 0, "with --github-output, the most shards to split the plan across: also append the\noutputs shard-count, shard-matrix and matrix")
	shardSize := fs.Int("shard-size", 1, "with --shards, the packages in a shard before another shard starts")
	perPackage := fs.Bool("per-package", false, "one go test invocation per package, with exactly its tests")
	strict := fs.Bool("strict", false, "exit with status 1 when the analysis fails, instead of selecting the full suite")
	quiet := fs.Bool("q", false, "do not print the summary to standard error")
	if err := fs.Parse(args); err != nil {
		return nil, 2
	}
	var buildFlags []string
	if *tags != "" {
		buildFlags = []string{"-tags=" + *tags}
	}
	if (*shards != 0 || *shardSize != 1) && *githubOutput == "" {
		fmt.Fprintln(os.Stderr, "gotia: --shards and --shard-size need --github-output, the file that receives the shard outputs")
		return nil, 2
	}
	if *shards < 0 || *shardSize < 1 {
		fmt.Fprintln(os.Stderr, "gotia: --shards must be 0 or more, and --shard-size 1 or more")
		return nil, 2
	}
	out := planFiles{json: *jsonOut, candidates: *candidates, githubOutput: *githubOutput,
		sharding: sharding{limit: *shards, size: *shardSize, perPackage: *perPackage}}
	patterns := fs.Args()
	if len(patterns) == 0 {
		patterns = []string{"./..."}
	}
	for _, pat := range patterns {
		// The patterns are printed as the full-suite plan, so a flag that
		// ended up among them must not reach go test.
		if strings.HasPrefix(pat, "-") {
			hint := "flags go before the patterns"
			if name == "test" {
				hint += ", and go test flags after --"
			}
			fmt.Fprintf(os.Stderr, "gotia: %q is not a package pattern; %s\n", pat, hint)
			return nil, 2
		}
	}

	fail := func(err any) (*planned, int) {
		fmt.Fprintf(os.Stderr, "gotia: analysis failed: %v\n", err)
		if *strict {
			return nil, 1
		}
		fmt.Fprintln(os.Stderr, "gotia: full suite")
		if out.candidates != "" || out.githubOutput != "" {
			// The shards need a plan and candidates to split, so a failed
			// analysis writes the full suite in every form.
			full := &gotia.Plan{Patterns: patterns, Full: &gotia.FullSuite{Reason: fmt.Sprint(err)},
				Packages: []gotia.PackagePlan{}, Files: []gotia.FileChange{}, Changed: []gotia.ChangedDecl{}}
			if err := out.write(full, *dir, buildFlags); err != nil {
				fmt.Fprintf(os.Stderr, "gotia: %v\n", err)
				return nil, 1
			}
		}
		return &planned{[]string{strings.Join(patterns, " ")}, *dir, buildFlags}, 0
	}
	defer func() {
		if r := recover(); r != nil {
			p, status = fail(fmt.Sprintf("internal error: %v", r))
		}
	}()

	opts := gotia.Options{Dir: *dir, Base: *base, ExactBase: *exact, Since: *since, BaseDir: *baseDir, HeadDir: *headDir,
		Patterns: patterns, ConfigFile: *config, CacheDir: *cacheDir, NoCache: *noCache, BuildFlags: buildFlags}
	plan, err := gotia.BuildPlan(opts)
	if err != nil {
		return fail(err)
	}
	if err := out.write(plan, *dir, buildFlags); err != nil {
		return fail(err)
	}
	if !*quiet {
		plan.Summary(os.Stderr)
	}
	return &planned{plan.Lines(*perPackage), *dir, buildFlags}, 0
}

// planFiles are the files that `gotia plan` writes beside the lines it
// prints.
type planFiles struct {
	json, candidates, githubOutput string
	sharding                       sharding
}

// write writes each file whose name is set: the JSON plan, the candidates
// file and then the step outputs, so that a workflow that reads the outputs
// finds the files they describe.
func (o planFiles) write(plan *gotia.Plan, dir string, buildFlags []string) error {
	if o.json != "" {
		data, err := json.Marshal(plan, json.Deterministic(true), jsontext.WithIndent("  "))
		if err == nil {
			err = os.WriteFile(o.json, append(data, '\n'), 0o644)
		}
		if err != nil {
			return err
		}
	}
	// Listing the candidates of a full-suite plan runs the go command, so
	// it happens only for a file that needs them.
	var pkgs []string
	if o.candidates != "" || o.sharding.limit > 0 {
		pkgs = candidatePackages(plan, dir, buildFlags)
	}
	if o.candidates != "" {
		var buf bytes.Buffer
		for _, p := range pkgs {
			buf.WriteString(p + "\n")
		}
		if err := os.WriteFile(o.candidates, buf.Bytes(), 0o644); err != nil {
			return err
		}
	}
	if o.githubOutput == "" {
		return nil
	}
	lines, notes, err := stepOutputs(plan, pkgs, o.sharding)
	if err != nil {
		return err
	}
	for _, note := range notes {
		fmt.Fprintln(os.Stderr, "gotia: "+note)
	}
	return appendOutputs(o.githubOutput, lines)
}

// candidatePackages lists the packages to split across shards: the
// packages of the plan, or every package of the patterns when the plan is
// the full suite.
func candidatePackages(plan *gotia.Plan, dir string, buildFlags []string) []string {
	if plan.Full == nil {
		pkgs := make([]string, len(plan.Packages))
		for i, p := range plan.Packages {
			pkgs[i] = p.Package
		}
		return pkgs
	}
	// If the packages cannot be listed, the patterns themselves are the
	// only candidate: whichever shard is given them runs the full suite.
	cmd := exec.Command("go", slices.Concat([]string{"list"}, buildFlags, []string{"--"}, plan.Patterns)...)
	cmd.Dir = dir
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		fmt.Fprintf(os.Stderr, "gotia: go list: %v; the patterns are the only candidate\n", err)
		return []string{strings.Join(plan.Patterns, " ")}
	}
	return strings.Fields(string(out))
}

func runShard(args []string) int {
	fs := flag.NewFlagSet("shard", flag.ContinueOnError)
	planFile := fs.String("plan", "", "plan written by 'gotia plan --json'")
	pkgFile := fs.String("packages", "-", "the packages of this shard, one per line, such as the output of 'depot tests split'; - reads standard input")
	perPackage := fs.Bool("per-package", false, "one go test invocation per package, with exactly its tests")
	strict := fs.Bool("strict", false, "fail when a package of the shard is not in the plan, instead of leaving it out;\nfor shards that split the candidates file of the plan")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *planFile == "" {
		fmt.Fprintln(os.Stderr, "gotia: usage: gotia shard --plan plan.json [--packages FILE] [--strict] [command...]")
		return 2
	}
	fail := func(err error) int {
		fmt.Fprintf(os.Stderr, "gotia: shard: %v\n", err)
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
	var in io.Reader = os.Stdin
	asked := false
	fs.Visit(func(f *flag.Flag) { asked = asked || f.Name == "packages" })
	if !asked && stdinIsTerminal() {
		fmt.Fprint(os.Stderr, `gotia: shard: standard input is a terminal, so there are no packages to read.
Pipe in the packages of this shard, one per line, or name a file that holds them:

  gotia shard --plan plan.json --packages shard.txt
`)
		return 2
	}
	if *pkgFile != "-" {
		f, err := os.Open(*pkgFile)
		if err != nil {
			return fail(err)
		}
		defer f.Close()
		in = f
	}
	var pkgs []string
	sc := bufio.NewScanner(in)
	for sc.Scan() {
		if line := strings.TrimSpace(sc.Text()); line != "" {
			pkgs = append(pkgs, line)
		}
	}
	if err := sc.Err(); err != nil {
		return fail(err)
	}
	if missing := plan.Unplanned(pkgs); *strict && len(missing) > 0 {
		// Nothing runs: a shard that ran the rest would report the tests
		// of these packages as passed.
		shown := missing[:min(len(missing), 5)]
		return fail(fmt.Errorf("%d of the %d packages of this shard are not in the plan, so their tests would not run: %s",
			len(missing), len(pkgs), strings.Join(shown, " ")))
	}
	lines := plan.Shard(pkgs).Lines(*perPackage)
	if fs.NArg() == 0 {
		for _, line := range lines {
			fmt.Println(line)
		}
		return 0
	}
	status, err := runLines(fs.Args(), lines, "")
	if err != nil {
		return fail(err)
	}
	return status
}

// runLines runs the command once for each line, with the arguments of the
// line added, in dir or in the current directory when dir is empty. Every
// invocation runs even when one fails, so the run reports all its failures.
// The status is 1 when an invocation failed. The error is set when an
// invocation could not start or was stopped by a signal, and no later one
// runs.
func runLines(command, lines []string, dir string) (status int, err error) {
	for _, line := range lines {
		cmd := exec.Command(command[0], slices.Concat(command[1:], strings.Fields(line))...)
		cmd.Dir = dir
		cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			if exit, ok := errors.AsType[*exec.ExitError](err); !ok || exit.ExitCode() < 0 {
				return 0, err
			}
			status = 1
		}
	}
	return status, nil
}

func runReport(args []string) int {
	fs := flag.NewFlagSet("report", flag.ContinueOnError)
	planFile := fs.String("plan", "", "plan written by 'gotia plan --json'")
	asJSON := fs.Bool("json", false, "print the title, summary and text of a GitHub check run as JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *planFile == "" || fs.NArg() > 0 {
		fmt.Fprintln(os.Stderr, "gotia: usage: gotia report --plan plan.json [--json]")
		return 2
	}
	fail := func(err error) int {
		fmt.Fprintf(os.Stderr, "gotia: report: %v\n", err)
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
	rep := plan.Report()
	if *asJSON {
		data, err := json.Marshal(rep, jsontext.WithIndent("  "))
		if err != nil {
			return fail(err)
		}
		os.Stdout.Write(append(data, '\n'))
		return 0
	}
	fmt.Printf("### %s\n\n%s\n", rep.Title, rep.Summary)
	if rep.Text != "" {
		fmt.Printf("\n<details><summary>Changes and selected tests</summary>\n\n%s\n\n</details>\n", rep.Text)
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
	if fs.NArg() == 0 && stdinIsTerminal() {
		fmt.Fprint(os.Stderr, `gotia: audit: standard input is a terminal, so there is no test output to read.
Pipe in the 'go test -json' output of a run of every test, or name a file that holds it:

  go test -json ./... | gotia audit --plan plan.json
  gotia audit --plan plan.json test-output.json
`)
		return 2
	}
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

// stdinIsTerminal reports whether standard input is a terminal. A command
// that reads one waits for typing that nobody intends to do.
func stdinIsTerminal() bool {
	fi, err := os.Stdin.Stat()
	if err != nil || fi.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	// The null device is a character device too, but reading it ends at once.
	null, err := os.Stat(os.DevNull)
	return err != nil || !os.SameFile(fi, null)
}

func runConfig(args []string) int {
	const verbs = "gotia: usage: gotia config ignore|full|map|remove|list [flags] [paths]"
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, verbs)
		return 2
	}
	verb := args[0]
	if !slices.Contains([]string{"ignore", "full", "map", "remove", "list"}, verb) {
		fmt.Fprintln(os.Stderr, verbs)
		return 2
	}
	fs := flag.NewFlagSet("config "+verb, flag.ContinueOnError)
	dir := fs.String("C", ".", "directory inside the checkout; paths are relative to it")
	config := fs.String("config", "", "config file (default: .gotia.json at the root of the checkout)")
	packages := new(string)
	if verb == "map" {
		packages = fs.String("packages", "", "import paths of the packages whose tests read the files, separated by commas")
	}
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	fail := func(err error) int {
		fmt.Fprintf(os.Stderr, "gotia: config: %v\n", err)
		return 2
	}
	for _, arg := range fs.Args() {
		if strings.HasPrefix(arg, "-") {
			return fail(fmt.Errorf("%q is not a path; flags go before the paths", arg))
		}
	}
	var pkgs []string
	for pkg := range strings.SplitSeq(*packages, ",") {
		pkg = strings.TrimSpace(pkg)
		if strings.HasPrefix(pkg, ".") || strings.HasPrefix(pkg, "/") {
			return fail(fmt.Errorf("%q is not an import path such as example.com/shop/internal/testdb", pkg))
		}
		if pkg != "" {
			pkgs = append(pkgs, pkg)
		}
	}
	switch {
	case verb == "list" && fs.NArg() > 0:
		return fail(errors.New("list takes no paths"))
	case verb != "list" && fs.NArg() == 0:
		return fail(fmt.Errorf("%s needs a path or a pattern", verb))
	case verb == "map" && len(pkgs) == 0:
		return fail(errors.New("map needs --packages, the import paths of the packages whose tests read the files"))
	}

	f, err := gotia.OpenConfig(*dir, *config)
	if err != nil {
		return fail(err)
	}
	before := configLines(f.Config)
	if verb == "list" {
		if len(before) == 0 {
			fmt.Fprintf(os.Stderr, "gotia: no rules in %s\n", f.Path)
		}
		for _, line := range before {
			fmt.Println(line)
		}
		return 0
	}
	for _, arg := range fs.Args() {
		pat, err := f.Pattern(arg)
		if err != nil {
			return fail(err)
		}
		switch verb {
		case "ignore":
			f.AddIgnore(pat)
		case "full":
			f.AddFull(pat)
		case "map":
			f.AddMap(pat, pkgs)
		case "remove":
			f.Remove(pat)
		}
	}
	after := configLines(f.Config)
	if slices.Equal(before, after) {
		fmt.Fprintf(os.Stderr, "gotia: no change to %s\n", f.Path)
		return 0
	}
	if err := f.Save(); err != nil {
		return fail(err)
	}
	// The rules that went and the rules that came say everything the edit
	// did, including a pattern that moved from one kind of rule to another.
	for _, line := range before {
		if !slices.Contains(after, line) {
			fmt.Println("- " + line)
		}
	}
	for _, line := range after {
		if !slices.Contains(before, line) {
			fmt.Println("+ " + line)
		}
	}
	return 0
}

// configLines lists the rules of a config, one pattern per line.
func configLines(c *gotia.Config) []string {
	var lines []string
	for _, pat := range c.Full {
		lines = append(lines, "full    "+pat)
	}
	for _, pat := range c.Ignore {
		lines = append(lines, "ignore  "+pat)
	}
	for _, m := range c.Map {
		for _, pat := range m.Paths {
			lines = append(lines, "map     "+pat+" -> "+strings.Join(m.Packages, ", "))
		}
	}
	return lines
}

func runRedundant(args []string) int {
	fs := flag.NewFlagSet("redundant", flag.ContinueOnError)
	var opts gotia.RedundantOptions
	fs.StringVar(&opts.Dir, "C", ".", "directory where the go command runs")
	fs.StringVar(&opts.Base, "base", "", "compare all cases in the packages selected against this git revision")
	fs.DurationVar(&opts.Timeout, "timeout", 2*time.Minute, "time limit per test invocation")
	fs.IntVar(&opts.MaxTests, "max-tests", 0, "maximum leaf cases per package, zero for all")
	fs.BoolVar(&opts.Mutate, "mutate", false, "compare per-case condition and boundary mutations")
	fs.BoolVar(&opts.Timings, "timings", false, "include isolated durations and weight the cover by measured cost")
	tags := fs.String("tags", "", "build tags, as for go test -tags")
	quiet := fs.Bool("q", false, "suppress progress")
	output := fs.String("json", "", "write JSON to this file, or - for standard output")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *tags != "" {
		opts.BuildFlags = []string{"-tags=" + *tags}
	}
	if !*quiet {
		opts.Log = os.Stderr
	}
	opts.Patterns = fs.Args()
	rep, err := gotia.Redundant(opts)
	if err == nil && *output != "" {
		var data []byte
		data, err = json.Marshal(rep, json.Deterministic(true), jsontext.WithIndent("  "))
		if err == nil {
			data = append(data, '\n')
			if *output == "-" {
				_, err = os.Stdout.Write(data)
			} else {
				err = os.WriteFile(*output, data, 0644)
			}
		}
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "gotia: redundant: %v\n", err)
		return 2
	}
	if *output != "-" {
		rep.Write(os.Stdout)
	}
	return 0
}
