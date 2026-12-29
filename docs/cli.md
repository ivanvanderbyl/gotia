# Plan, run and report tests

`gotia plan` prints the arguments for `go test` without running tests.
`gotia test` computes the same plan and runs it. Both take the same
selection flags. See [your first test plan](README.md) for a runnable example.

## Choose the comparison

| What you want to test | Command |
|---|---|
| Staged and unstaged changes, including new files | `gotia plan --base HEAD` |
| The whole branch plus local edits | `gotia plan --base origin/main` |
| Everything that differs from a specific revision, including changes on the other branch | `gotia plan --exact-base --base origin/main` |
| Two directories without Git | `gotia plan --base-dir ../before --head-dir ../after` |

By default, gotia compares the merge base of `--base` and `HEAD` with
the files on disk. Fetch the target branch first if your local copy is
stale. A shallow checkout needs enough history to reach the merge base.
Git lists untracked files too, except those it ignores. Save plans, logs
and test binaries outside the checkout so they don’t affect the next run.

**Choose a base explicitly.** Omitting `--base` outside directory mode
causes an analysis error. By default that selects the full suite.

Directory mode compares regular files in both trees, excluding `.git`.
It doesn’t use Git ignore rules. Analysis runs in the head tree. If you use
`gotia test` in this mode, set `-C ../after` as well: `-C` determines where
the test command runs.

## Run selected tests

Put gotia flags before package patterns and `go test` flags after `--`:

```bash
gotia test --base HEAD -- -v -count=1
gotia test --base origin/main --tags integration ./internal/... -- -race
gotia test -C services/shop --base origin/main ./...
```

Patterns limit the **tests** under consideration, including on a full-suite
fallback. A change outside those packages can still affect their tests.
The default is `./...` from the chosen directory. Run once per module or
specify the package patterns you normally give `go test` in your workspace.

gotia sets `-run` and passes `--tags` to the analysis and to `go test`.
Don’t pass `-run` or `-tags` after `--`. Flags after `--` only affect test
execution. If you use `//go:build race` to change which code compiles,
account for that tag when planning a race build.

Invocations run in sequence, even after a test failure. A flag such as
`-coverprofile` that writes to a single file leaves only the last
invocation’s output.

## Read a plan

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
- A successful plan with no lines has no tests to run. Don’t substitute an
  empty argument list into `go test`: that would test the current package.

The summary goes to standard error. Use `-q` to suppress it. To save a plan
and inspect it with `jq`, use a fresh output directory:

```bash
out=$(mktemp -d)
gotia plan --base origin/main --strict --json "$out/plan.json"
jq '.packages[] | {package, whole, reason, tests}' "$out/plan.json"
```

Read `full_suite` **before** counting packages. Both a full plan and an
empty plan can have `packages: []`.

| JSON field | How to use it |
|---|---|
| `base`, `head`, `patterns` | Check the revisions, uncommitted changes and requested package scope. |
| `full_suite.reason` | If present, run every test matching `patterns`. |
| `packages[].whole`, `reason` | Run the whole package when `whole` is true. The reason explains why. |
| `packages[].tests[].name`, `why` | For filtered packages, follow a test’s references to the changed declaration. |
| `files[].effect`, `detail` | Check how gotia [classified the file](selection.md). |
| `changed[].coverage` | For a non-test function or method, `tests`, `start-up` or `none` describes static reachability, not measured coverage. |
| `stats` | Compare package and test counts, index use and analysis time in milliseconds. |
| `since` | Inspect a second comparison or its `skipped` reason. |

For example, the [shipping tutorial](README.md) produces this entry in
`packages[].tests`:

```json
{
  "name": "TestLargeOrder",
  "why": ["example.com/shop.TestLargeOrder", "example.com/shop.FreeShipping"]
}
```

## Troubleshoot an unexpected plan

| Symptom | What to check |
|---|---|
| `analysis failed` followed by `full suite` | Check `git merge-base origin/main HEAD`, `go list -deps -test ./...` and your config. Use the same directory, tags and patterns as the failing run. |
| The full suite runs even with `--strict` | A valid plan can deliberately select everything. Read `full_suite.reason`, for example for an unmapped file outside a package. |
| A package runs in full | Check `packages[].reason` for start-up code, shared assets or dependency changes. |
| Unexpected tests run | Look at `git status --short` for untracked files. Try `--per-package` to avoid shared filters. |
| A test seems to be missing | Check the base, tags, patterns and `files`. Remove `--since` and [audit the cumulative plan](diagnostics.md#audit-a-plan). |
| `no test depends on` a changed function | Check `changed[].coverage`. Use [`gotia explain`](diagnostics.md#explain-a-function) on the current function to investigate. |

On analysis error, `plan` normally prints the requested package patterns
and exits 0. `test` runs those patterns. `--strict` makes either command
exit 1 without printing arguments or running tests. **`--json` alone does
not write a fallback plan on analysis error**. Use `--strict` and check
the exit status before reading the file. With `--candidates` or
`--github-output`, a non-strict fallback also writes the requested files
for the full suite, provided the files can be written.

## Cache the index

gotia keeps an index in a `gotia` directory inside the Go build cache. Restore
the Go build cache between CI runs to keep the index. Use `--cache-dir DIR`
to store the index elsewhere or `--no-cache` to bypass it. This is separate
from Go’s test result cache. Pass `-- -count=1` to force the tests to run.

To measure the effect, compare `gotia plan --no-cache --base origin/main`
with a second cached run on the same change. On one repository with 410
test packages and 4 CPUs, a cold plan took 15 to 28 seconds and 3 to 4 GB of
memory. A cached plan took about 6 seconds and 450 MB. Measure the whole CI
job, including planning, before deciding whether selection saves time.

## Plan only what changed since the last passing run

If CI already passed on an earlier push to the pull request, set
`LAST_PASSING_COMMIT` to the SHA of the checkout it tested. If you don’t
have that commit locally, run `git fetch origin "$LAST_PASSING_COMMIT"`
first. Fetching an ancestor of `HEAD` with `--depth=1` can hide the merge
base with `origin/main`.

```bash
gotia plan --base origin/main --since "$LAST_PASSING_COMMIT"
```

gotia selects the intersection of two plans: the whole branch against
`--base` and the working tree against the exact `--since` commit. For
example, if the first push changes shipping and the next push only changes
stock, only the affected stock tests need to run again. After a rebase,
the second comparison includes changes from the target branch, so shipping
tests can run again if those changes affect them.

Use a passing target branch and a successful run of the same suite. A run
that passed all the tests gotia selected counts. A failed, cancelled or
plan-only run does not. On GitHub, the default `pull_request` checkout
tests the merge commit (`GITHUB_SHA`), which can differ from the branch tip.

If the `--since` comparison fails, gotia keeps the whole branch plan and
records the reason in `since.skipped`. `--since` requires `--base` and
doesn’t work in directory mode. The
[GitHub Action](github-actions.md#reuse-a-passing-run) can find the
revision for you.

## Report a plan

`gotia report` renders the [saved JSON plan](#read-a-plan) as Markdown.
It does not reanalyse the checkout or run any tests. The examples use
`$out` from the step that saved `plan.json`. In GitHub Actions, run these
commands in that same step or set `out` to the directory containing the plan.

To append the report to the job summary:

```bash
gotia report --plan "$out/plan.json" >> "$GITHUB_STEP_SUMMARY"
```

With `--json` it prints the `title`, `summary` and `text` of a GitHub check
run. In a trusted job with `checks: write`, set `GH_TOKEN` for the GitHub
CLI and `HEAD_SHA` to the pull request head SHA. This pipeline publishes a
neutral check using that output:

```bash
gotia report --plan "$out/plan.json" --json |
  jq --arg sha "$HEAD_SHA" \
    '{name: "gotia", head_sha: $sha, status: "completed", conclusion: "neutral", output: .}' |
  gh api "repos/$GITHUB_REPOSITORY/check-runs" --input -
```

## Exit statuses

| Command | 0 | 1 | 2 |
|---|---|---|---|
| `plan`, `test` | Plan printed or tests passed, including an empty selection | Strict analysis error, failed test run or failed fallback output | Invalid flags or a command that couldn’t start or stopped by signal |
| [`shard`](sharding.md) | Printed or ran the shard successfully | A test command failed | Bad input, strict package mismatch or execution error |
| [`audit`, `verify`](diagnostics.md) | No omissions or violations found | Omitted failure or graph violation | Invalid input or analysis error |
| [`explain`](diagnostics.md#explain-a-function), [`redundant`](redundant.md) | Produced a report, even with findings | Unused | Invalid input or analysis error |
| `report`, [`config`](selection.md) | Success | Unused | Invalid input or I/O error |

Use `gotia help` for the command list. See [sharding](sharding.md) for
`--candidates`, `--github-output`, `--shards` and `--shard-size`.
