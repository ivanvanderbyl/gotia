# gotia

gotia reads a change to a Go repository and prints the `go test` arguments
that run only the tests the change can affect. It selects single test
functions and single [testify](https://github.com/stretchr/testify) suite
methods, not only packages.

```bash
gotia plan --base origin/main | xargs -r -L1 go test
```

gotia is built for pull request checks in CI. Its rule is that running too
many tests is acceptable and running too few is not. It leaves a test out only
when it can show that the change does not reach it. When it cannot read
something, it selects more tests, up to the full suite.

gotia requires Go 1.27 or later.

## Install

```bash
go install github.com/ivanvanderbyl/gotia/cmd/gotia@latest
```

## Commands

| Command | Purpose |
|---|---|
| `gotia plan` | Print the `go test` arguments for the tests a change can affect. |
| `gotia audit` | Compare a plan with a run of every test, and list failures the plan leaves out. |
| `gotia verify` | Check the analysis of a repository against what its tests execute. |
| `gotia explain` | Report which branches and conditions of one function the tests exercise. |

Run `gotia <command> -h` for the flags of a command.

## Select tests with `gotia plan`

`gotia plan` compares the working tree with a base revision. By default the
comparison starts at the merge base of `--base` and `HEAD`, which is what a
pull request changes. The checkout must contain that merge base, so a shallow
CI checkout needs enough history to reach it.

Each line of standard output is the argument list of one `go test`
invocation:

```console
$ gotia plan --base origin/main
example.com/shop/cmd/server example.com/shop/internal/config
-run=^(TestFee|TestTotal)$|^TestCheckoutSuite$/^(TestRefund)$ example.com/shop/checkout example.com/shop/fee
```

- A line without `-run` runs every test of the listed packages.
- A line with `-run` runs the selected tests of the listed packages. The
  filter is the union of the filters of those packages. If a selected name
  also exists in another package on the line, that test runs too.
- With `--per-package`, each filtered package gets its own line and exactly
  its own tests.
- No output means that no test can observe the change. `xargs -r` then runs
  nothing.

A summary goes to standard error. `--json FILE` also writes the plan as JSON:
what each changed file was taken to mean, the changed declarations, and for
every selected test the chain of references that connects it to a change.

### When the analysis fails

If gotia cannot analyse the change, it prints the package patterns, so the
full suite runs, and writes the reason to standard error. The exit status is
still 0. Use `--strict` to get exit status 1 and no output instead.

### Functions that no test reaches

The summary lists every changed function or method that no test depends on:

```console
gotia: no test depends on func example.com/shop/fee.Unused (fee/fee.go:34)
```

The JSON plan records the same information in the `coverage` field of each
changed declaration: `tests`, `start-up` or `none`.

### Use in CI

```bash
gotia plan --base "origin/$BASE_BRANCH" --json gotia-plan.json > gotia-args.txt
xargs -r -L1 go test < gotia-args.txt
```

`xargs` exits with a non-zero status when a `go test` invocation fails.

gotia keeps an index in a `gotia` directory inside the Go build cache. Restore
the Go build cache between CI runs to keep the index. Use `--cache-dir` to
store the index elsewhere.

## What a change selects

gotia builds a graph of references between the package-level declarations of
the repository: functions, methods, types, variables and constants. A test is
selected when a chain of references connects it to a changed declaration, and
every package on the chain is linked into the binary of that test.

| Change | Tests selected |
|---|---|
| Comments or formatting in a Go file | Only the tests that read Go source from disk. |
| A function, method, type, variable or constant | The tests that refer to it, directly or through other declarations. |
| A method | Also the tests that call a method of the same name and signature through an interface, and the tests that convert a value of its type to an interface. |
| A declaration that package initialisation or `TestMain` depends on | Every test of each binary that links it. |
| A file named in a `//go:embed` directive | The tests that depend on the embedding variable. |
| Any other file in a package directory, such as `testdata` | Every test of each binary that links the package. |
| A dependency version in `go.mod` | Every test of each binary that links a package of a changed module. |
| A package added to or removed from the dependencies of a test binary, when the package runs code at start-up | Every test of that binary. |
| The `go`, `toolchain`, `godebug` or `module` directive of `go.mod`, or `go.work` | The full suite. |
| A file outside every package directory that no config rule covers | The full suite. |
| `.gotia.json` | The full suite. |

A test that parses Go files, loads packages, runs the `go` command or `git`,
or names a `.go` file in a test file is taken to read Go source from disk. It
runs whenever any Go file changes.

A package that uses cgo, assembly or `//go:linkname` cannot be read from
source. A change in such a package selects every test of each binary that
links it.

## Configure files that are not Go source

gotia reads `.gotia.json` at the root of the repository. Use `--config` to
name another file. The config says what a changed file means when it is not
Go source.

```json
{
  "full": [".github/workflows/test.yml"],
  "ignore": ["docs/", "README.md", "/.gitignore"],
  "map": [
    {"paths": ["migrations/"], "packages": ["example.com/shop/internal/testdb"]}
  ]
}
```

| Key | Meaning |
|---|---|
| `full` | A change to a matching file selects the full suite. gotia checks these rules first. |
| `ignore` | No test reads a matching file. |
| `map` | The tests of the listed packages read the matching files. A change selects every test of each binary that links one of those packages. |

Patterns are relative to the root of the repository:

- `dir/` matches everything under `dir`.
- A pattern without a slash matches a file name in any directory.
- Any other pattern is matched one path segment at a time. `*` matches within
  a segment and `**` matches any number of directories. A leading slash
  anchors a name to the root, as in `/README.md`.

A Go file that is compiled into the build is always analysed. An `ignore`
rule does not hide it, and a `map` rule adds to the tests that the analysis
selects.

## Try selection beside the full suite with `gotia audit`

Before selection decides a build, run it beside the full suite and compare:

```bash
gotia plan --base origin/main --json gotia-plan.json > /dev/null
go test -json ./... > test-output.json
gotia audit --plan gotia-plan.json test-output.json
```

`gotia audit` lists each test that failed in the full run and is not in the
plan, and exits with status 1 if there is one. Such a test either fails
whatever the change is, or was wrongly left out.

## Check the analysis with `gotia verify`

Selection is correct only if every function a test runs is connected to that
test in the graph. `gotia verify` tests that claim. It runs each test of the
given packages alone under coverage, and reports every function the test
executed that the graph does not connect to it.

```bash
gotia verify --max-tests 10 ./internal/...
```

A reported function means that gotia could leave out a test that a change to
that function affects. The command exits with status 1 if it reports one.

## Find untested branches with `gotia explain`

`gotia explain` takes a position inside a function. It runs the tests that
depend on the function against a copy with probes written in, and reports
what the tests did not exercise. The copy is passed to the `go` command as an
overlay, so the working tree is not modified.

```console
$ gotia explain --mutate fee/fee.go:14
# fee.Charge (fee/fee.go:8-32)

Tests that depend on it: 3 (3 pass). Tests that executed it: 3.

## Findings

1. [branch-not-taken] fee/fee.go:9: The body of `if amount <= 0` (line 9) was never entered: the condition was false in every test that reached it (TestLarge, TestSmall, fix/api.TestPreview). Add a test that makes it true and asserts the result.
2. [boundary-not-exercised] fee/fee.go:13: `amount > limit` (line 13) was evaluated with amount less than limit (TestSmall) and with amount greater than limit (TestLarge, fix/api.TestPreview), but never with the two equal. Add a test at the boundary amount == limit and assert the result.
3. [condition-outcome-missing] fee/fee.go:13: `vip` in `if amount > limit && !vip` (line 13) was false every time it was evaluated (TestLarge, fix/api.TestPreview). No test makes it true.
```

This output is shortened. The full report also lists every branch and condition with the tests that
produced each outcome. `--json` prints the report as JSON.

| Finding | Meaning |
|---|---|
| `untested` | No test depends on the function, or none of the tests that were run executed it. |
| `branch-not-taken` | No test took one arm of an `if`, `switch`, `select` or loop. |
| `condition-outcome-missing` | One operand of `&&` or `\|\|` was only true, or only false. |
| `boundary-not-exercised` | A `<`, `<=`, `>` or `>=` comparison never ran with equal operands. |
| `not-asserted` | With `--mutate`: gotia inverted the condition and every test that evaluates it still passed. |
| `failing-test` | A test fails or times out before any change is made. |

By default `gotia explain` builds at most 3 test binaries and runs at most 50
tests, starting with the package of the function. Change the limits with
`--max-packages` and `--max-tests`. The report says how many tests it did not
run.

## Use gotia as a library

```go
plan, err := gotia.BuildPlan(gotia.Options{Dir: ".", Base: "origin/main"})
if err != nil {
	// The change was not analysed. Run every test.
}
for _, line := range plan.Lines(false) {
	fmt.Println(line)
}
```

`gotia.Verify`, `gotia.Explain` and `gotia.Audit` are the library forms of
the other commands.

## Limits

gotia analyses the source and the dependency graph of the repository. It does
not see the following, so a change to one of them selects no tests:

- Environment variables, command-line flags and the Go toolchain that CI
  installs, unless `go.mod` changes with it.
- Databases, services and other state outside the repository.
- A file in the directory of one package that the tests of another package
  read, when the test binary does not link the first package and no `map`
  rule names the file.

Add a `full` or `map` rule for each file or setting of this kind that affects
your tests.

gotia does not decide which implementation an interface value holds. A change
to a method selects the tests that call any method of that name and signature
through an interface. This selects more tests than necessary.

On a repository with 410 test packages and 4 CPUs, a plan with an empty index
took 15 to 28 seconds and 3 to 4 GB of memory. With the index cached, a plan
took about 6 seconds and 450 MB.
