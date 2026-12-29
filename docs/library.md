# Build a test plan from Go

Use the `gotia` package if you need to inspect or distribute a plan inside
your own test runner. `BuildPlan` analyses the checkout without running the
tests. If you just want to execute the plan, use [`gotia test`](cli.md#run-selected-tests).

## Print the arguments for a checkout

Use Go 1.27 or later. In a new directory **outside** the checkout you want
to analyse, create a small Go module:

```bash
go mod init example.com/plan
go get github.com/ivanvanderbyl/gotia@v0.1.12
```

Save this as `main.go`:

```go
package main

import (
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/ivanvanderbyl/gotia"
)

func main() {
	dir := flag.String("dir", ".", "directory to analyse")
	base := flag.String("base", "HEAD", "Git revision to compare against")
	flag.Parse()

	opts := gotia.Options{Dir: *dir, Base: *base, Patterns: []string{"./..."}}
	plan, err := gotia.BuildPlan(opts)
	if err != nil {
		fmt.Fprintln(os.Stderr, "analysis failed, selecting the full suite:", err)
		fmt.Println(strings.Join(opts.Patterns, " "))
		return
	}
	plan.Summary(os.Stderr)
	for _, line := range plan.Lines(false) {
		fmt.Println(line)
	}
}
```

Point `-dir` at a Git checkout. For example, if you kept the temporary
repository from [your first test plan](README.md) in `$demo`, run:

```bash
go run . -dir "$demo" -base HEAD
```

Standard output matches `gotia plan -C "$demo" --base HEAD`. Each line
contains arguments for one `go test` invocation in that directory. Don’t
evaluate the line as shell code: `-run` expressions contain shell operators.

## Handle all plan outcomes

| Result | What your runner should do |
|---|---|
| `err != nil` | Stop the job or run the full requested package patterns. Don’t use the returned plan. |
| `plan.Full != nil` | Run all `plan.Patterns`. `plan.Full.Reason` explains why. |
| `!plan.Runs()` | Skip the test command. An empty argument list would run the current package. |
| Otherwise | Use `plan.Lines(false)` or inspect each `plan.Packages` entry. `Whole` selects the entire package. Otherwise use `Tests` and each test’s `Name` and `Why`. |

`Lines` handles both full and empty plans. Pass `true` for separate filters
per package. **Don’t decide from `len(plan.Packages)` alone**: both full
and empty plans can have zero package entries.

## Configure analysis

- `Dir` sets the working directory for Go commands. `Patterns` defaults to
  `./...`. Set `BuildFlags` to values such as `[]string{"-tags=integration"}`
  and pass the same flags to your test command. `Lines` doesn’t add them.
- `Base` selects the merge base with `HEAD` unless `ExactBase` is true.
  Use `Since` only with a [known passing revision](cli.md#plan-only-what-changed-since-the-last-passing-run).
  If the comparison fails, `plan.Since.Skipped` explains why gotia kept the
  cumulative plan. Check `plan.Since != nil` before reading it.
- To compare directories without Git, set `BaseDir` and `HeadDir` together
  instead of `Base` and `Since`. Go commands run in `HeadDir`.
- `ConfigFile` overrides the repository’s [`.gotia.json`](selection.md).
  `CacheDir` overrides the index directory in the Go build cache. `NoCache`
  disables index reads and writes.

## Other integrations

| Task | Public API |
|---|---|
| Render a report | `plan.Report()` returns a `Title` and Markdown `Summary` and `Text` for a [GitHub check](cli.md#report-a-plan). |
| [Split a plan](sharding.md) | Compute `n` with `gotia.ShardCount(len(packages), limit, size)`. For `n > 0`, `gotia.Deal(packages, n)` assigns packages in turn. Call `plan.Shard` with each group. For full plans, first expand `plan.Patterns` with `go list`. |
| [Audit failures](diagnostics.md#audit-a-plan) | Pass the plan and an `io.Reader` of `go test -json` events to `gotia.Audit`. Inspect `Omitted` after checking the error. |
| Run diagnostic tests | `gotia.Verify`, `gotia.Explain` and `gotia.Redundant` take their corresponding options structs. Unlike the CLI, zero `MaxTests` and `MaxPackages` in `ExplainOptions` mean unlimited. |
| Edit configuration | `gotia.OpenConfig(dir, file)` opens the config. Use `Pattern` to convert a path, then `AddFull`, `AddIgnore`, `AddMap` or `Remove`. Call `Save` to persist the change. |

See the [Go package reference](https://pkg.go.dev/github.com/ivanvanderbyl/gotia)
for signatures and option types.
