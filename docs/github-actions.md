# Run gotia in GitHub Actions

Save this workflow as `.github/workflows/test.yml` in a repository with
`go.mod` at the root. It runs selected tests on pull requests and the full
suite on pushes to `main`. If you’re evaluating selection, start by
[auditing the plan](diagnostics.md#audit-a-plan) alongside your full run.

```yaml
name: Go tests
on:
  pull_request:
  push:
    branches: [main]

permissions:
  contents: read

jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - uses: actions/setup-go@v5
        with:
          go-version-file: go.mod
      - uses: ivanvanderbyl/gotia@v0.1.12
        with:
          test: true
```

Use `test-flags: -race -count=1` in place of `test: true` to pass flags to
`go test`. The action runs each line of the plan, even after a test fails,
and fails the step if any invocation fails. An empty plan runs no tests.

## Plan without running tests

Omit both `test` and `test-flags` to get the plan and a job summary. For
example, replace the gotia step with these steps to run the tests yourself
on Ubuntu. `-r` prevents `xargs` from calling `go test` on an empty plan.

```yaml
- id: gotia
  uses: ivanvanderbyl/gotia@v0.1.12
- run: xargs -r -L1 go test -count=1 < "$ARGS_FILE"
  env:
    ARGS_FILE: ${{ steps.gotia.outputs.args-file }}
```

If you set `working-directory` or `tags`, use the same directory and
`-tags` in your own test step. To run tests in **other jobs**, use the
[matrix or artifact workflow](sharding.md). A path on the planning runner
won’t exist on a different runner.

## Set up the runner

- Put Go 1.21 or later on `PATH`. The action builds gotia from the specified
  revision with `GOTOOLCHAIN=auto`. An older Go installation needs network
  access to download Go 1.27 for that build. The plan and tests use your
  project’s Go settings.
- Start with the default checkout. The action fetches up to 1,000 commits
  of history from `origin` to find the merge base. If it warns that it
  can’t reach the merge base, set `fetch-depth: 0` on `actions/checkout`.
- Run the action before other steps write into the checkout. Untracked
  files count as changes, and the action warns about them.
- `base` defaults to the base commit of a pull request. Other events have
  no default base. With no base or an unreachable merge base, gotia falls
  back to the full suite. If you set `strict: true`, the step fails instead.

## Reuse a passing run

On a second push to a pull request, `since: last-passing` keeps only the
tests affected by both the entire pull request and the changes since a
passing checkout. For example, a test of an unchanged package can stay out
if it passed on the first push. Grant `actions: read` for the lookup:

```yaml
name: Incremental Go tests
on: pull_request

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
      - uses: ivanvanderbyl/gotia@v0.1.12
        with:
          since: last-passing
          test: true
```

The action records the checked-out commit in a workflow artifact if the
checkout is clean and matches `github.sha`. It searches up to 100 successful
pull request runs of the same workflow for an unexpired artifact matching
the pull request number, job ID and matrix index. The runner needs `gh` and
`unzip`. If no usable checkout is available, the action plans the whole
change against `base`.

**A passing workflow must mean the tests passed.** A plan-only workflow
that never runs the tests is not a valid baseline. Keep the target branch
green and use the same packages, build tags and matrix configuration. After
changing the test configuration, establish a fresh passing baseline before
reusing results. Use `last-passing` only once per job to avoid duplicate
artifact names. See [how `--since` handles rebases](cli.md#plan-only-what-changed-since-the-last-passing-run).

## Inputs

| Input | Default | Meaning |
|---|---|---|
| `base` | Pull request base SHA | Compare the working tree with the merge base of this revision and `HEAD`. |
| `since` | | A passing commit, or `last-passing` to find a previous successful pull request run. Without one, the plan covers the whole change against `base`. |
| `packages` | `./...` | Package patterns, separated by spaces. |
| `working-directory` | `.` | Directory for planning and testing. In a nested module, also point `go-version-file` at that module’s `go.mod`. |
| `strict` | `false` | Fail the step when the analysis fails. |
| `shards` | `0` | Maximum number of shards. `0` disables sharding. |
| `shard-size` | `1` | Start one shard per group of this many packages, up to `shards`. |
| `tags` | | Build tags, as for `go test -tags`, for the plan and for the tests the action runs. |
| `plan-flags` | | More `gotia plan` flags, such as `--per-package`, separated by spaces. |
| `test` | `false` | Run the tests of the plan after planning. |
| `test-flags` | | `go test` flags, such as `-race`, separated by spaces. Setting them also runs the tests. `-run` and `-tags` are not allowed: the plan sets `-run`, and `tags` sets the build tags. |
| `cache` | `true` | Restore and save the index, keyed on `go.sum`. |
| `cache-dir` | `~/.cache/gotia` | Index directory. |

## Outputs

Set `id: gotia` on the action step to read `steps.gotia.outputs.run` and
the other outputs. The action writes files under `$RUNNER_TEMP/gotia`.
Copy them before calling the action again in the same job.

| Output | Meaning |
|---|---|
| `plan` | Path to the [JSON plan](cli.md#read-a-plan) for `audit`, `report` or `shard`. |
| `args-file` | Path to the `go test` arguments, one invocation per line. |
| `run` | `true` if the plan selects tests, even in plan-only mode. |
| `full-suite` | `true` if the plan selects the entire requested suite. |
| `candidates` | With `shards` above 0, path to the list of packages to split. |
| `shard-count` | With sharding enabled, the number of jobs to start. An empty plan gives `0`. |
| `shard-matrix` | With sharding enabled, a JSON array of shard indexes such as `[0,1]`. |
| `matrix` | With sharding enabled, a JSON job matrix containing each shard’s index and test arguments. |
