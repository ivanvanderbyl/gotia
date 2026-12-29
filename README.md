# `gotia`: Go Test Impact Analysis

Pronounced **GOH-shuh**.

gotia runs only the Go tests that a pull request can affect, so you stop
paying CI runners to run the rest. It selects single test functions and single
[testify](https://github.com/stretchr/testify) suite methods, not only
packages.

```bash
gotia test --base origin/main
```

In GitHub Actions, after `actions/checkout` and `actions/setup-go`:

```yaml
- uses: ivanvanderbyl/gotia@v0.1.0
  with:
    test: true
```

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/how-it-works-dark.png">
  <img src="docs/how-it-works-light.png" width="840" alt="A one-line change in the function Fee. gotia finds the changed function, follows what calls it (Total, then Refund), and runs only the three tests that reach it: TestFee, TestTotal and TestCheckoutSuite/TestRefund. Every other test is skipped.">
</picture>

## Why gotia

A CI runner costs money for every minute that it is busy. GitHub Actions and
Depot both charge for runner time, and a pull request that changes one
function still runs every test in the repository.

Coding agents make the suite grow faster. They write tests far faster than
people do, so the number of tests, and the runner time that each pull request
uses, rises faster than it used to.

gotia reduces the runner time and keeps every test:

- **Run less on every pull request.** A change runs the tests that can reach
  it, and no others. When no test can observe the change, nothing runs.
- **Get results sooner.** A smaller run finishes earlier, for the people who
  wait for CI and for the agents that work against it.
- **Keep the whole suite.** You do not have to delete or skip slow tests to
  control the bill. With the GitHub Action, a push to `main` still runs every
  test by default.
- **Run too many tests, not too few.** gotia leaves a test out only when it
  can show that the change does not reach it. When it cannot read something,
  it selects more tests, up to the full suite.
- **Check the selection before you rely on it.**
  [`gotia audit`](#try-selection-beside-the-full-suite-with-gotia-audit)
  compares a plan with a run of your full suite and lists every failed test
  that the plan left out.
- **Plan in seconds.** On a repository with 410 test packages, a plan took
  about 6 seconds with the index cached, and 15 to 28 seconds without it.

How much runner time you save depends on your repository: the size of the
suite, and how much of it a typical change reaches. To measure it, run gotia
in a second job beside your full suite, and compare the time of the two jobs
on your own pull requests before you change your CI.

## Install

gotia requires Go 1.27 or later.

```bash
go install github.com/ivanvanderbyl/gotia/cmd/gotia@latest
```

Every pull request merged into `main` is released with the next patch
version, such as `v0.1.3`. The
[releases](https://github.com/ivanvanderbyl/gotia/releases) list what each one
changed. In CI, pin a release instead of `latest`. The examples in this README
pin `v0.1.0`.

## Commands

| Command | Purpose |
|---|---|
| `gotia test` | Run the tests a change can affect. |
| `gotia plan` | Print the `go test` arguments for those tests, and run nothing. |
| `gotia shard` | Print or run the part of a plan that falls in one shard's packages. |
| `gotia report` | Describe a plan in Markdown, or as the text of a GitHub check run. |
| `gotia audit` | Compare a plan with a run of every test, and list failures the plan leaves out. |
| `gotia verify` | Check the analysis of a repository against what its tests execute. |
| `gotia explain` | Report which branches and conditions of one function the tests exercise. |
| `gotia redundant` | Compare the behaviour, assertions and mutation kills of individual test cases. |
| `gotia config` | Add rules to `.gotia.json` and remove them. |

Run `gotia <command> -h` for the flags of a command.

## Run the affected tests with `gotia test`

`gotia test` plans the change and then runs `go test` for the plan. It takes
the flags and package patterns of `gotia plan`, which the next section
describes. Flags after `--` go to `go test`:

```bash
gotia test --base origin/main -- -race -count=1
```

A plan often needs more than one `go test` invocation, because `go test`
applies one `-run` filter to all the packages it is given. `gotia test` runs
the invocations one after another.

- Every invocation runs, even when an earlier one fails. The exit status is 1
  if one failed.
- When no test can observe the change, nothing runs and the exit status is 0.
- If gotia cannot analyse the change, the full suite runs. With `--strict`,
  nothing runs and the exit status is 1.
- `--tags` applies to the analysis and to `go test`. `-run` and `-tags` are
  not accepted after `--`.
- A `go test` flag that names one output file, such as `-coverprofile`, keeps
  only the output of the last invocation.

## Select tests with `gotia plan`

`gotia plan` compares the working tree with a base revision. By default the
comparison starts at the merge base of `--base` and `HEAD`, which is what a
pull request changes. The checkout must contain that merge base, so a shallow
CI checkout needs enough history to reach it.

`gotia plan` prints the plan and runs nothing. Use it to save the plan, to
split it across shards, or to run the invocations yourself:

```bash
gotia plan --base origin/main | xargs -r -L1 go test
```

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
gotia test --base "origin/$BASE_BRANCH" --json gotia-plan.json
```

The command exits with a non-zero status when a `go test` invocation fails.

gotia keeps an index in a `gotia` directory inside the Go build cache. Restore
the Go build cache between CI runs to keep the index. Use `--cache-dir` to
store the index elsewhere.

## Plan only what changed since the last passing run

A pull request that is pushed to again, or rebased, has already run most of
its tests. `--since` names a commit at which the tests of the change passed,
such as the commit that the last passing CI run of the pull request tested:

```bash
gotia plan --base origin/main --since "$LAST_PASSING_COMMIT"
```

gotia then plans twice against the same head, from `--base` and from
`--since`, and selects only the tests that are in both plans:

- A test that the change since `--since` cannot affect behaves as it did at
  that commit, where it passed.
- A test that the change since `--base` cannot affect behaves as it does on
  the base branch.

After a rebase, the change since `--since` includes what the base branch
gained, so a test of the pull request runs again when the base branch changed
something it depends on. A second plan reuses the index of the first and adds
little time.

- **The commit must be one whose tests passed.** A run that itself ran a
  gotia plan counts. A failed or cancelled run does not: name the last run
  that passed, or leave `--since` out.
- **The base branch must pass its own tests,** for example because a merge
  queue runs every test. `--since` relies on that for the tests it leaves
  out, as `--base` does.
- **Name the tree that the run tested.** A `pull_request` workflow tests the
  merge of the pull request with its base branch, which is `GITHUB_SHA`, not
  the head commit of the pull request.
- **The checkout must contain the commit.** Fetch it first, for example with
  `git fetch --depth=1 origin "$LAST_PASSING_COMMIT"`.

If gotia cannot compare with `--since`, the plan covers the whole change, and
the summary says why. The JSON plan records the comparison in its `since`
field. `--since` does not work with `--base-dir` and `--head-dir`.

## Split a plan across shards

`gotia plan --candidates FILE` also writes the packages of the plan to split,
one import path per line. A tool that splits by package, such as
[`depot tests split`](https://depot.dev/docs/ci/how-to-guides/split-tests),
gives each shard some of them. `gotia shard` reads the packages of one shard
and prints the `go test` arguments of the part of the plan in those packages,
with the same `-run` filters as the unsharded plan:

```bash
gotia plan --base origin/main --json plan.json --candidates candidates.txt > /dev/null
depot tests split --candidates-file candidates.txt --candidate-type classname \
  --timings-type classname --index 0 --total 2 > shard.txt
gotia shard --plan plan.json --packages shard.txt --strict
```

Shards that are given every candidate between them run every test the plan
selects, and no package runs in two shards. `gotia shard` leaves out a
package that the plan does not select. With `--strict` it fails instead, and
runs nothing. Use `--strict` whenever the packages of a shard come from the
candidates file, so that a shard that was given the candidates of another
plan cannot pass without running its tests. With a command after the flags,
`gotia shard` runs it once for each line instead, and exits with status 1 if
any run fails. With `go test -json` as the command, gotestsum can record the
shard in one JUnit report, whose classnames are the package import paths that
Depot keeps timings for:

```bash
gotestsum --junitfile junit.xml --jsonfile test-output.json --raw-command -- \
  gotia shard --plan plan.json --packages shard.txt --strict -- go test -json -timeout=4m
depot tests report junit.xml
```

When the analysis fails, `--candidates` lists every package of the patterns
and `--json` writes a full-suite plan, so each shard runs its packages in full.
An empty candidates file means no test can observe the change. Without
`--candidates`, `gotia plan` behaves as described above.

### Let the plan decide the shards

In a workflow, `gotia plan --github-output "$GITHUB_OUTPUT"` also writes the
plan as step outputs, so that later jobs need no script to read it:

```bash
gotia plan --base origin/main --json plan.json --candidates candidates.txt \
  --shards 4 --shard-size 100 --github-output "$GITHUB_OUTPUT" > /dev/null
```

| Output | Value |
|---|---|
| `run` | `true` when the plan runs any test. |
| `full-suite` | `true` when every test must run. |
| `shard-count` | With `--shards`: the number of shards to start. |
| `shard-matrix` | With `--shards`: the shard indexes, such as `[0,1]`, for shards that split the candidates themselves. |
| `matrix` | With `--shards`: a job matrix whose entries have the `go test` arguments of one shard each. |

`--shards` is the most shards to start. A plan starts one shard for every
`--shard-size` packages or part of that, so with `--shards 4 --shard-size 100`
a plan of 100 packages runs in one shard and a plan of 101 in two. The default
size of 1 starts as many shards as the plan has packages, up to the limit. A
plan that runs no test has a `shard-count` of 0 and an empty matrix.

When the analysis fails, the outputs describe the full suite, as the plan and
the candidates file do. If gotia itself cannot run, there are no outputs, so
give the jobs that read them a default that runs every test.

## Report a plan

`gotia report --plan plan.json` describes a plan written by
`gotia plan --json` in Markdown: what it selects, the changed functions that
no test depends on, and what every changed file and declaration was taken to
mean. Add it to the job summary:

```bash
gotia report --plan plan.json >> "$GITHUB_STEP_SUMMARY"
```

With `--json` it prints the `title`, `summary` and `text` of a GitHub check
run, each inside the size that GitHub accepts. This publishes the plan as a
check run on the head commit of a pull request, from a job with the
`checks: write` permission:

```bash
gotia report --plan plan.json --json |
  jq --arg sha "$HEAD_SHA" \
    '{name: "gotia", head_sha: $sha, status: "completed", conclusion: "neutral", output: .}' |
  gh api "repos/$GITHUB_REPOSITORY/check-runs" --input -
```

## Run as a GitHub Action

The action plans the tests for a change and, when you ask it to, runs them:

```yaml
- uses: actions/checkout@v4
- uses: actions/setup-go@v5
  with:
    go-version-file: go.mod
- uses: ivanvanderbyl/gotia@v0.1.0
  with:
    test-flags: -race
```

With `test-flags`, the action runs `go test` with those flags once for each
line of the plan, and the step fails if an invocation fails. Set `test: true`
to run the tests without more flags. Without either input, the action only
plans, and you run the plan yourself:

```yaml
- id: gotia
  uses: ivanvanderbyl/gotia@v0.1.0
- run: xargs -r -L1 go test < "${{ steps.gotia.outputs.args-file }}"
```

The action builds gotia from its own revision, restores and saves the index
with `actions/cache`, writes the plan to `$RUNNER_TEMP` and adds the summary
to the job summary.

- **Go:** The action needs Go 1.21 or later on `PATH`. When that Go is older
  than 1.27, the action downloads Go 1.27 to build gotia. The plan and the
  tests still use your Go.
- **Checkout:** The default checkout of one commit is enough. The action
  fetches up to 1000 commits of history from `origin` to find the merge base
  with `base`. If it cannot, it warns and the plan is the full suite. Check
  out with `fetch-depth: 0` in that case.
- **Order:** Run the action before anything writes into the checkout. gotia
  counts untracked files as changes, and the action warns about them.
- **Events:** `base` defaults to the base commit of a pull request. On other
  events, such as a push, the plan is the full suite unless you set `base`.

To narrow a pull request plan to changes since its last passing push, set
`since: last-passing` and give the workflow `actions: read` permission:

```yaml
permissions:
  contents: read
  actions: read

jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - uses: actions/setup-go@v5
        with:
          go-version-file: go.mod
      - uses: ivanvanderbyl/gotia@v0.1.0
        with:
          since: last-passing
          test: true
```

The action records the checked-out commit in a workflow artifact and looks
for it in the latest 100 successful pull request runs of the same workflow
and job. It uses the pull request number and matrix job index to match runs.
The first run, a missing or expired artifact, an API error, and other events
use the whole change against `base`. A checkout with uncommitted files or a
commit other than `github.sha` is not recorded for a later run. The action
needs `gh` and `unzip` on the runner for this lookup.

Use this option only when a successful workflow run means the same tests,
packages, build tags, and matrix configuration passed. The target branch
must also pass its tests. If the test configuration changes, run the whole
change before relying on a passing run. The action uses the checked-out
merge commit rather than the pull request head, so base-branch changes are
included in the comparison. Do not call the action more than once with
`last-passing` in the same job: each call would use the same artifact name.

| Input | Default | Meaning |
|---|---|---|
| `base` | the pull request's base commit | Revision to compare with. Without one, the plan is the full suite. |
| `since` | | A passing commit, or `last-passing` to find a previous successful pull request run. Without one, the plan covers the whole change against `base`. |
| `packages` | `./...` | Package patterns, separated by spaces. |
| `working-directory` | `.` | Where the go command runs. |
| `strict` | `false` | Fail the step when the analysis fails. |
| `shards` | `0` | Most shards to split across. `0` does not shard. |
| `shard-size` | `1` | Packages in a shard before another shard starts. |
| `tags` | | Build tags, as for `go test -tags`, for the plan and for the tests the action runs. |
| `plan-flags` | | More `gotia plan` flags, such as `--per-package`, separated by spaces. |
| `test` | `false` | Run the tests of the plan after planning. |
| `test-flags` | | `go test` flags, such as `-race`, separated by spaces. Setting them also runs the tests. `-run` and `-tags` are not allowed: the plan sets `-run`, and `tags` sets the build tags. |
| `cache` | `true` | Restore and save the index, keyed on `go.sum`. |
| `cache-dir` | `~/.cache/gotia` | Index directory. |

Outputs: `plan` (JSON plan path), `args-file` (argument lines path), `run`
(`true` when any test runs), `full-suite`, and with `shards` above 0,
`matrix` (a job matrix with the `go test` arguments of each shard),
`candidates` (path), `shard-count` (one shard for every `shard-size` packages
of the plan, up to `shards`) and `shard-matrix` (such as `[0,1]`).

### Shard with a job matrix

With `shards` above 0, the `matrix` output is a job matrix for
`strategy.matrix`. Each entry has the `go test` argument lines of one shard:

```json
{"include": [
  {"shard": 0, "args": "example.com/shop/boot\n-run=^(TestFee|TestTotal)$ example.com/shop/fee"},
  {"shard": 1, "args": "-run=^(TestRefund)$ example.com/shop/checkout"}
]}
```

Plan in one job and give the output to the matrix of another. The matrix jobs
need Go and a checkout, but neither gotia nor the plan:

```yaml
jobs:
  plan:
    runs-on: ubuntu-latest
    outputs:
      run: ${{ steps.gotia.outputs.run }}
      matrix: ${{ steps.gotia.outputs.matrix }}
    steps:
      - uses: actions/checkout@v4
      - uses: actions/setup-go@v5
        with:
          go-version-file: go.mod
      - id: gotia
        uses: ivanvanderbyl/gotia@v0.1.0
        with:
          shards: 4

  test:
    needs: plan
    if: needs.plan.outputs.run == 'true'
    name: Test shard ${{ matrix.shard }}
    runs-on: ubuntu-latest
    strategy:
      fail-fast: false
      matrix: ${{ fromJSON(needs.plan.outputs.matrix) }}
    steps:
      - uses: actions/checkout@v4
      - uses: actions/setup-go@v5
        with:
          go-version-file: go.mod
      - run: xargs -r -L1 go test <<< "$ARGS"
        env:
          ARGS: ${{ matrix.args }}
```

- **Keep the `if`.** When no test can observe the change, `include` is empty,
  and GitHub Actions fails a job whose matrix has no entries.
- **Add your own flags.** Put flags such as `-race` after `go test`. If you
  set the `tags` input, also pass `-tags` here.
- **Set `name`.** Without it, the job name includes the arguments.
- **The split is by package, not by time.** The action deals the packages of
  the plan to the shards in turn and does not know how long each takes.
- **A large entry loses its `-run` filters.** A job receives its entry in an
  environment variable, which Linux limits to 128 KiB. A shard whose
  arguments exceed 100 kB runs its packages in full, and the log of the
  action says so.

### Shard by timings on Depot CI

To balance the shards by recorded timings, plan in one job and pass the plan
and candidates to a matrix that splits them with `depot tests split`. Every
shard must split the same candidates file with the same total:

```yaml
jobs:
  plan:
    runs-on: depot-ubuntu-24.04
    outputs:
      matrix: ${{ steps.gotia.outputs.shard-matrix }}
      shards: ${{ steps.gotia.outputs.shard-count }}
    steps:
      - uses: actions/checkout@v4
      - uses: actions/setup-go@v5
        with:
          go-version-file: go.mod
      - id: gotia
        uses: ivanvanderbyl/gotia@v0.1.0
        with:
          shards: 4
      - uses: actions/upload-artifact@v4
        with:
          name: gotia-plan
          path: |
            ${{ steps.gotia.outputs.plan }}
            ${{ steps.gotia.outputs.candidates }}

  test:
    needs: plan
    if: needs.plan.outputs.shards != '0'
    runs-on: depot-ubuntu-24.04
    strategy:
      fail-fast: false
      matrix:
        shard: ${{ fromJSON(needs.plan.outputs.matrix) }}
    steps:
      - uses: actions/checkout@v4
      - uses: actions/setup-go@v5
        with:
          go-version-file: go.mod
      - uses: actions/download-artifact@v4
        with:
          name: gotia-plan
          path: ${{ runner.temp }}/gotia
      - run: |
          go install github.com/ivanvanderbyl/gotia/cmd/gotia@v0.1.0
          go install gotest.tools/gotestsum@latest
      - run: |
          depot tests split --candidates-file "$RUNNER_TEMP/gotia/candidates.txt" \
            --candidate-type classname --timings-type classname \
            --index ${{ matrix.shard }} --total ${{ needs.plan.outputs.shards }} > "$RUNNER_TEMP/shard.txt"
          gotestsum --junitfile junit.xml --jsonfile test-output.json --raw-command -- \
            gotia shard --plan "$RUNNER_TEMP/gotia/plan.json" --packages "$RUNNER_TEMP/shard.txt" --strict \
            -- go test -json -timeout=4m
      - if: always()
        run: depot tests report junit.xml
```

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
| A file outside every package directory that no rule covers | The full suite. |
| `.gotia.json`, `.gitattributes`, `AGENTS.md`, `CLAUDE.md` or a file under `.agents/` | No tests, unless a `full` or `map` rule matches the file. |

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

As in a `.gitignore` file, a pattern with a slash that matches a directory
also matches every file under it. `docs/*` covers `docs/guide/intro.md`, and
`pkg/*/testdata` covers the files in each of those directories. The directory
names of a `dir/` pattern can use `*` too, as in `pkg/*/testdata/`. A pattern
without a slash matches file names only.

gotia ignores these files without a rule:

- `.gotia.json` at the root of the repository.
- `.gitattributes` in any directory.
- `AGENTS.md` and `CLAUDE.md` in any directory, and every file under
  `.agents/` at the root. They hold guidance for coding agents.
- Files that git ignores. gotia takes the changed files from git, and git
  does not list an ignored file. A tracked file is part of the change even
  when a `.gitignore` pattern matches it.

A `full` or `map` rule that matches a file of the first three kinds takes
precedence, so add one if your tests read such a file. For example, add a
rule if `.gitattributes` changes the content that git checks out for files
that your tests read.

Because a change to `.gotia.json` selects no tests, a pull request that adds
an `ignore` rule and also changes a file the rule matches runs no tests for
that file.

A Go file that is compiled into the build is always analysed. An `ignore`
rule does not hide it, and a `map` rule adds to the tests that the analysis
selects.

### Edit the config with `gotia config`

`gotia config` adds rules and removes them, so that you do not have to write
the patterns by hand:

```bash
gotia config ignore docs/ README.md
gotia config full .github/workflows/test.yml
gotia config map --packages example.com/shop/internal/testdb migrations/
gotia config remove docs/
gotia config list
```

Each command prints the rules that it removed and the rules that it added:

```console
$ gotia config ignore docs/ README.md
+ ignore  docs/
+ ignore  /README.md
```

- A path is relative to the current directory. gotia writes the pattern that
  matches only that file or directory, so `README.md` at the root becomes
  `/README.md`.
- An argument with `*`, `?` or `[` is a pattern, relative to the root of the
  repository. Quote it so that the shell does not expand it, as in
  `gotia config ignore '**/*.md'`.
- A pattern has one meaning. `gotia config ignore docs/` also removes `docs/`
  from the `full` and `map` rules. A pattern can be mapped to more than one
  set of packages.
- Flags go after the verb, as in `gotia config ignore -C docs guide/`.
  `--config` names another file.

gotia writes the file with one pattern per line.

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

`gotia audit` does not run any test. Without a file, it reads the test output
from standard input:

```bash
go test -json ./... | gotia audit --plan gotia-plan.json
```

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

## Compare test cases with `gotia redundant`

Run this on a small package first. It executes tests, including their setup
and side effects. It never edits a test or skips one in a plan.

```bash
gotia redundant ./internal/fee
gotia redundant --base origin/main ./...
gotia redundant --mutate --json redundancy.json ./internal/fee
```

The comparison is within each test binary. With `--base`, gotia uses the
ordinary cumulative plan to pick **packages**, then includes their unchanged
tests as peers. For example, if a new test checks the same result as an
existing test, the report can point at the existing one even when the plan
would only run the new one. Where the plan identifies added or modified
top-level tests, their rows carry that declaration's change. This compares
the current cases with each other, without running the base revision.

gotia builds once per package with an overlay that uses the branch and
boundary probes from [explain](#find-untested-branches-with-gotia-explain).
It runs each Test function in isolation. When it discovers subtests, it
reruns each leaf by its full name, including nested table rows and suite
methods. It records the functions, arms, condition outcomes and comparison
boundaries each case exercises in the package under test.

If a leaf filter runs multiple tests, as it can for siblings named `a` and
`a/b`, gotia reports the affected leaves as inconclusive and withholds
the package's suggested cover.

For checks such as `if got != want { t.Fatal(got) }`, gotia builds Go SSA
(single static assignment form) for the test binary's workspace packages.
It uses the call stack recorded at a reached assertion to bind helper
parameters to that invocation's arguments. It follows assignments, return
slots, projections, branch joins, receivers, closure captures and writes
through local aliases. It also recognises common assert, require and suite
calls and checks in workspace helper files that import testing or testify.

For example, `check(t, quote.Total)` can match a direct comparison against
the same expected value. Passing `quote.Tax` through the same helper gives
different evidence even if both fields currently contain the same number.
A result from a dependency can contribute to the assertion fingerprint
even though branch coverage and mutation probes target the package under test.

In JSON, `assertion_flows` links possible sources (including result slots
and named fields) to reached checks and their fingerprints. For checks
with more than 64 sources, follow each `shared_flow_ids` entry to the
matching `id` in the package's `shared_flows`. Each entry contains the
site, assertion fingerprint and sorted source list. A case can use both
forms. A flow is a static dependency. It does not prove that a particular
branch ran.

Calls outside the workspace generally contribute their identity, receiver,
arguments and result slot. These are marked opaque. Models for common
library operations include JSON decoding, collection comparisons and
writes into local `strings.Builder` and `bytes.Buffer` values. The analysis
also follows JSON decoder destinations, scanner inputs and diagnostics,
and in-place sorting of local slices. For a local SHA-256, SHA-512 or
FNV hash, it tracks writes before `Sum`, including writes through helper
parameters and captured variables. An unknown escape prevents this
shortcut. Gob encoders writing to a local buffer and the Go type checker's
diagnostic and import callbacks also have explicit models.

For straight-line functions with scalar results, gotia caches which
arguments contribute to each return slot. It reuses a result within an
assertion only when the contributing argument fingerprints match.
Branches, pointer reads and dynamic dispatch still use the full traversal.
Within an assertion, repeated visits to the same call site from the same
caller share one set of bindings. A closure in a single-assignment cell
can be resolved through captures. For a constructor that stores a callback
on a fresh receiver, gotia follows that receiver to calls of the field,
including through `sync.Once.Do` and `sync.WaitGroup.Go` closures.
Reassignment or escape prevents the field binding.

For a fresh local channel, gotia can follow a primitive value from one send
to one receive, including a send in a directly called goroutine. It must
account for all uses of that channel. Multiple sends, unknown consumers,
channel closure and selects prevent this shortcut.

A separate model covers a local channel with one worker function launched
using `WaitGroup.Go`, a single send site, and a read after `Wait` and
`close`. The worker can run for each loop iteration. The result depends
on the possible sends and their conditions, including the possibility of
reading the zero value. Gotia makes no prediction about scheduling or
which worker finishes first. Tracking lock operations does not establish
race freedom.

For recursive functions that only compute values, gotia can link a call
back to the same result slot and track its transformed arguments. Unknown
calls, shared writes and unsupported parameter types prevent this shortcut.
For private literal globals and constant compiled regular expressions,
gotia checks consumers across the package, including initialisers and
tests, before treating the value as read-only. An escaped pattern or
a call to `Longest` rules out that shortcut. For error sentinels created
with `errors.New` and a constant message, it checks assignments and
address-taking across the loaded module graph, including external tests.
The fingerprint preserves each sentinel's identity. Gotia also recognises
private string sets and IP networks built once from constants or private
literal slices. The builder, its inputs and all consumers must pass the
read-only checks.

The analysis tracks changes made by `copy`, `delete` and `clear`. It treats
`append` as a possible write to the original backing array, even when the
caller discards the result. For a supported hash, `io.Copy` can contribute
the contents of a fresh `strings.NewReader` or `bytes.NewBufferString`
with no other consumers.
Successful Testify comparisons with a concrete `*testing.T` can inspect
their data arguments without triggering an unknown write. This model
excludes custom callbacks, suite receivers and destinations such as
the target of `ErrorAs`.

For range tables, `table_values` holds bounded digests of observed fields,
including method receivers and directly used range bindings (`$key` and
`$value`). Slice digests include capacity as well as contents. For inline
subtests, gotia associates values computed before `t.Run` with the
iterations whose callbacks ran. A name used only to label a subtest
contributes no input evidence. If the assertion depends on a
table read that was never observed, gotia reports incomplete data flow.
Cases exceeding 8,192 table reads are excluded from reduction proposals.

`table_rows` preserves combinations of fields read in the same iteration.
For example, rows (1, 3) and (2, 4) are distinguishable from (1, 4) and
(2, 3), even though the column values match. Row order and repeated
identical readings do not affect comparison. Gotia sorts map entries and
does not call custom formatting methods.

For table values under a directory returned by an instrumented
`testing.T.TempDir` call, gotia hashes the directory's creation order
and relative path. This keeps the random root out of the report and
preserves separate roots and filenames. The test sees the original path.
Other sources of randomness, including concurrent allocation order, can
still change the evidence.

When a dependency cannot be resolved reliably, `flow_limits` explains why.
`partial_flow_ids` links to the package's `partial_flows`, where each
unresolved check, source list and set of limits is recorded once. Gotia
excludes such cases from duplicate and subsumption matches and skips
their mutation runs. Any incomplete flow suppresses the package's
suggested cover.

After a complete baseline run, gotia can rule out single-test coverage
even when it cannot resolve every assertion. It intersects the lists of
cases sharing each observation. If only one case remains, its
`distinguishing_evidence` lists the observations that ruled out every peer.
Complete cases marked `overlapping` can also carry this evidence.

For this one-way check, gotia prefers reached functions and test statements
over branch outcomes and table values that may vary between runs.
`test_operations` identifies reached statements by typed calls, fields,
operators and digests of constants. A statement probe records reaching the
statement, not the result of evaluating every subexpression. Test locations,
subtest labels and log messages are not evidence of distinct intent.
When a table value is missing or exceeds the read budget, its column can
match any value on that case and gotia ignores row combinations across the
package. Other observations can still distinguish cases. Limited discovery
or an unsuccessful baseline disables this check. It never establishes
redundancy or supplies a suggested cover.

For a counted range loop containing a single inline `t.Run`, gotia can
identify repeated setup when the callback does not use the index. Each
iteration must reach the same write to a package variable and have matching
observations and incomplete assertion flows. The `repetition` record gives
the write site, variable, iteration count and peers. Keep these iterations
together. Isolated execution cannot establish whether state carries over.

With `--mutate`, gotia reruns each passing case with complete flows against
each non-loop condition the case evaluated, one mutation at a time. It
flips the outcome and changes strictness in a separate run when an ordering
comparison saw equal operands.
Gotia verifies that the mutated condition ran. Only an attributed failure
of the selected leaf counts as a kill. If the parent fails before the
subtest starts or the Go test runner reports a bounds or nil pointer panic,
gotia requires the same outcome on a second run. It records these in
`blocked_mutants`, excludes that case from consolidation and continues with
the remaining conditions. Blocked mutations count towards `mutations_run`
once each, without counting as kills or survivors. Timeouts, inconsistent
replays and other abnormal exits remain inconclusive. This can take
many more invocations than an ordinary test run. Use `--max-tests N` to
limit the cases per package (default all). Discovery can still execute the
whole parent. `--timeout` bounds individual runs (default two minutes).

| Classification | Interpretation within the observations |
|---|---|
| `duplicate` | Same evidence as the named representative. |
| `representative` | First of a set of equal cases, preferring unchanged tests. |
| `subsumed` | Another single case contains all its evidence and more. |
| `overlapping` | Other cases collectively cover it but no single case does. |
| `unique` | At least one observation belongs only to this case. |
| `distinct` | With partial evidence, no single peer contains all the reported baseline observations. |
| `stateful repetition` | Matching iterations at one counted subtest site repeatedly write shared state. Keep all iterations. |
| `incidental` | Reached code without a recognised assertion or mutation kill. |
| `inconclusive` | Unreliable execution, missing probes or unresolved evidence with a possible covering peer. |

`--json FILE` writes the evidence and a suggested cover. Use `--json -` for
JSON on standard output. The cover is a greedy estimate of which cases
preserve the union of observations. It keeps incidental and unobserved cases
and is withheld for limited or unsuccessful runs. By default each case has
equal cost. `--timings` includes elapsed nanoseconds and weights the cover by
isolated run time, including process startup and setup. These costs vary
between runs and are not CI savings.

**Review candidates manually.** Equal observations do not prove equivalence.
Setup and cleanup count towards each case. Pointer writes are conservative
and can include stores on other paths. Reflection, concurrent effects,
third-party callbacks, external state and complex escaping aliases are
not fully modelled. Only a subset of Go checks and mutations is observed.
Check for distinct business examples, historical
regressions and side effects before consolidating any tests. A failed or
skipped baseline, timeout or crash never supplies evidence for redundancy.
The command is advisory. Reported results exit 0, argument or analysis
errors exit 2. Continue to run the tests normally.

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

`gotia.Verify`, `gotia.Explain`, `gotia.Redundant`, `gotia.Audit` and `gotia.OpenConfig` are the
library forms of the other commands.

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

## Contributing

Bug reports and pull requests are welcome. See
[CONTRIBUTING.md](CONTRIBUTING.md).
