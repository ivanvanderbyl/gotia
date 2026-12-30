# Check selection and find gaps in tests

| Question | Command | Does it run tests? |
|---|---|---|
| Would this plan miss a failure in my full suite? | [`audit`](#audit-a-plan) | No, it reads saved results. |
| Does gotia know about the functions my tests actually execute? | [`verify`](#verify-the-reference-graph) | Yes, under coverage. |
| Which branches of one function do my tests miss? | [`explain`](#explain-a-function) | Yes, with probes in that function. |
| Do two cases check the same behaviour? | [`redundant`](redundant.md) | Yes, one case at a time. |

## Audit a plan

Before you let selection decide a CI build, keep running the full suite.
Save a [JSON plan](cli.md#read-a-plan) and the `go test -json` output for
the same checkout, package patterns and build tags. Don’t use `--since`
while checking the whole change.

```bash
(
  set -e
  out=$(mktemp -d)
  gotia plan --base origin/main --strict --json "$out/plan.json" > /dev/null
  status=0
  go test -count=1 -json ./... > "$out/tests.json" || status=$?
  gotia audit --plan "$out/plan.json" "$out/tests.json"
  exit "$status"
)
```

The subshell runs the audit even if a test fails. If the audit succeeds,
the script still returns the full run’s exit status. `--strict` prevents
an analysis error from turning into a full run with no plan file.

`audit` exits 1 for a failure outside the plan. Check whether the same
test fails on the base commit, whether it’s flaky, and whether it reads an
[unmapped file](selection.md). If the change caused the failure, keep the
full suite in CI and [report the omission](../CONTRIBUTING.md#bug-reports).

An audit with no omissions only accounts for the failures in that run.
If all tests passed, even an empty plan would pass the audit. Use `--json`
to print `tests`, `failed` and `omitted` as JSON. Without a test output
file, `audit` reads events from standard input.

## Verify the reference graph

`verify` can find a missing connection even when every test passes. It
runs tests individually under coverage, then compares the functions they
executed with the functions gotia thinks they can reach. Start with one
package or a sample of a larger suite:

```bash
out=$(mktemp -d)
gotia verify --max-tests 10 --json "$out/verify.json" ./...
```

`--max-tests 10` samples up to ten runs **per package**, spaced evenly
through the list. The default, `0`, runs them all. `--timeout` defaults
to two minutes per run. Use `--tags` to match your build.

A violation names the test and the function it executed without a known
connection. A change to that function could leave the test out of a plan.
`verify` exits 1 for violations. Also check `skipped`: runs that produced
no coverage profile contribute no evidence. A clean report only covers
the paths those tests took.

## Explain a function

Pass a file and a one-based line number inside the function. `explain`
finds the tests that depend on it, runs them and attributes each outcome
to a top-level test or Testify suite method. Go builds an instrumented copy
through an overlay, so gotia leaves the source file unchanged. The tests
still run their usual setup and can have side effects.

In the [shipping example](README.md#check-the-missing-case), two orders
exercise both branches of `items >= 3`. Neither checks equality. After
adding `TestThreeItems`, run:

```bash
gotia explain --mutate shipping.go:4
```

The report shows why the new test matters:

```text
  - negated: caught by TestLargeOrder, TestSmallOrder, TestThreeItems
  - operator changed to >: caught by TestThreeItems
```

`--mutate` reruns tests after changing one condition at a time. A test
that fails on the changed condition caught that mutation. If the tests
still pass, the change may have no observable effect, or the tests may
need a stronger assertion.

| Finding | What to check |
|---|---|
| `untested` | No test depends on the function, or none of the tests run actually called it. Check the package patterns and run limits. |
| `branch-not-taken` | Try an input that reaches the missing branch or loop body. |
| `condition-outcome-missing` | Make the operand of `&&` or `\|\|` take the missing outcome. Watch for short-circuit evaluation. |
| `boundary-not-exercised` | Try equal operands for a `<`, `<=`, `>` or `>=` comparison. |
| `not-asserted` | Check the result or side effect of the condition that survived mutation. |
| `failing-test` | Fix the failure or timeout in the unmodified test before interpreting the results. |

By default, `explain` builds at most 3 test binaries and runs at most 50
tests, starting with the function’s package. Check the report for tests it
didn’t run. Pass `--max-packages 0 --max-tests 0` to remove both limits.
The timeout is two minutes per test run. `--json` prints the report to
standard output. Findings are advisory: `explain` exits 0 with a report.
