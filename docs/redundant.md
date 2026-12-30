# Compare test cases with `gotia redundant`

Use `gotia redundant` to review tests that exercise the same code and make
similar assertions. It runs tests, including their setup and side effects.
It never edits your tests or changes which tests `gotia plan` selects.

Start in a small package. The first command compares its cases. The second
also checks which changes to conditions each case can detect. The third
limits the review to packages affected by your branch.

```bash
gotia redundant .
gotia redundant --mutate .
gotia redundant --base origin/main ./...
```

In the [shipping tutorial](README.md#check-the-missing-case), both
`TestLargeOrder` and `TestThreeItems` take the free shipping branch.
With `--mutate`, both catch a reversal of the condition. Only
`TestThreeItems` catches `>=` changing to `>`.
Taking the same branch does not make the tests interchangeable.

**Budget for repeated execution.** Each leaf (a test or subtest without
children) runs separately. `--mutate` can add many runs per leaf.
Use `--max-tests N` to limit the cases per
package (default all). Discovery can still execute the whole parent.
`--timeout` bounds individual runs (default two minutes).

## Read the classifications

gotia compares the evidence it observed: reached functions, branch and
condition outcomes, table inputs, recognised assertions and, if enabled,
mutations each case caught. A peer is another case in the same test binary.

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

## Review a suggested cover

A **cover** is a set of cases that together preserve all the observed
evidence. gotia chooses cases greedily, so the set need not be the
smallest possible. It keeps incidental and unobserved cases and withholds
the suggestion for incomplete runs.

- In text, the names after `Observed cover` are cases **outside** the
  cover. Review them for distinct intent.
- In JSON, `packages[].suggested_cover` lists cases **in** the cover. If
  the list is empty, check `limits` and each case’s `status` before drawing
  conclusions. `--json FILE` saves the report. `--json -` prints only JSON
  to standard output.

```bash
gotia redundant --json - . | jq '.packages[] | {package, limits, suggested_cover}'
```

By default each case has equal cost. `--timings` includes elapsed
nanoseconds and weights the cover by isolated run time, including process
startup and setup. These costs vary between runs and don’t predict CI savings.

**Review candidates manually.** Equal observations do not prove equivalence.
Check for distinct business examples, historical regressions and side effects.
Setup and cleanup count towards each case. Pointer writes can include stores
on other paths. Reflection, concurrent effects, third-party callbacks,
external state and complex escaping aliases can escape the analysis.
Continue to run your normal suite. The command exits 0 even with findings,
and 2 on argument or analysis errors.

## How gotia compares cases

The comparison is within each test binary. With `--base`, gotia uses the
ordinary cumulative plan to pick **packages**, then includes their unchanged
tests as peers. For example, if a new test checks the same result as an
existing test, the report can point at the existing one even when the plan
would only run the new one. Where the plan identifies added or modified
top-level tests, their rows carry that declaration’s change. This compares
the current cases with each other, without running the base revision.

gotia builds once per package with an overlay that uses the branch and
boundary probes from [`explain`](diagnostics.md#explain-a-function).
It runs each top-level test in isolation. When it discovers subtests, it
reruns each leaf by its full name, including nested table rows and suite
methods. It records the functions, arms, condition outcomes and comparison
boundaries each case exercises in the package under test.

If a leaf filter runs multiple tests, as it can for siblings named `a` and
`a/b`, gotia reports the affected leaves as inconclusive and withholds
the package’s suggested cover. A skipped or failing baseline, timeout or
crash never supplies evidence for redundancy.

### Assertions and helpers

For checks such as `if got != want { t.Fatal(got) }`, gotia traces the
values that reach the assertion. It uses the recorded call stack to match
helper parameters to the arguments of each call. The resulting fingerprint
describes what the case checks. gotia also recognises common Testify
`assert`, `require` and `suite` calls and checks in workspace helpers
that import `testing` or Testify.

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

### Library calls and shared state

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

### Table-driven tests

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

### Incomplete evidence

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

### Mutation results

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
replays and other abnormal exits remain inconclusive.
