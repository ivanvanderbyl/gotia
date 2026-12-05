# gotia — Go Test-Impact Analyser (Go 1.27+)

`gotia` is a conservative Go test-impact analyser and branch/assertion verifier designed for pull requests running on ephemeral CI runners (such as Depot CI with `GOCACHEPROG`).

It provides both an importable Go library (`github.com/ivanvanderbyl/gotia`) and a standalone CLI (`github.com/ivanvanderbyl/gotia/cmd/gotia`).

## Features

1. **Conservative PR Test-Impact Selection (`gotia plan`)**
   - Computes forward change impact from normalized Go 1.27 AST diffs and dual-revision `go list -deps -test` reachability maps (`ToReachMap`-style error backpropagation).
   - Evaluates **every** runnable candidate (`Test*`, `Fuzz*`, `Example*`, and `stretchr/testify/suite` methods) independently via scoped Variable Type Analysis (`golang.org/x/tools/go/callgraph/vta`) so discovering a direct caller never hides a reassigned callback or generic method instantiation.
   - Handles external module upgrades (including transitive external-test-only helpers) via whole-package fallback.
   - Persists reusable per-package semantic facts across ephemeral Depot CI runners using Go's `GOCACHEPROG` JSON-lines protocol (`encoding/json/v2` deterministic encoding), with automatic local `GOCACHE` disk fallback.
   - Emits pipe-ready `go test` invocations (`gotia plan ... | xargs -r -L1 go test`).

2. **Line-Level Branch, Short-Circuit & Assertion Explanation (`gotia explain`)**
   - Computes intra-procedural backward slices to identify which parameters and receivers influence a target condition.
   - Uses zero-working-tree-edit `go test -overlay` instrumentation to observe short-circuited `&&`/`||` operands and relational boundary states (`<`, `==`, `>`).
   - Executes targeted boundary micro-mutants (`<=` -> `<`, `&&` -> `||`, etc.) combined with Go 1.27 `runtime/pprof` `goroutineleak` detection and `go test -json` `OutputType` assertion attribution.

3. **Shadow CI Replay Auditing (`gotia shadow-audit`)**
   - Compares `gotia` plans against baseline `go test -json` runs, separating omitted assertion failures (`OutputType: "error"`), build breakages (`FailedBuild`), fallback reasons, peak RSS, analyser time, and net end-to-end wall time.

## Requirements

- **Go 1.27+** (uses `encoding/json/v2`, `encoding/json/jsontext`, `go/types.Hasher`, `strings.CutLast`, `sync.WaitGroup.Go`, `runtime/pprof` `goroutineleak`, and Go 1.27 generic-method ASTs).

## Installation

```bash
go install github.com/ivanvanderbyl/gotia/cmd/gotia@latest
```

Or add as a library dependency:

```bash
go get github.com/ivanvanderbyl/gotia@latest
```

## CLI Usage

```bash
# 1. Pipe per-package test selections directly to go test (saving JSON audit plan)
gotia plan \
  --base "$BASE_SHA" \
  --head "$HEAD_SHA" \
  --plan-out /tmp/gotia-plan.json \
| xargs -r -L1 go test -count=1

# 2. Single-line coalesced output (drops -run automatically if any package needs RUN_PACKAGE)
gotia plan --base "$BASE_SHA" --head "$HEAD_SHA" --coalesce | xargs -r go test

# 3. Explain what tests establish about a specific file:line
gotia explain pkg/checkout/preview.go:42 --format=json

# 4. Audit shadow CI execution against full baseline `go test -json`
gotia shadow-audit \
  --plan /tmp/gotia-plan.json \
  --baseline-json /tmp/baseline-test.json \
  --baseline-time /tmp/baseline-time.txt \
  --analysis-time /tmp/gotia-analysis-time.txt \
  --exec-time /tmp/gotia-exec-time.txt \
  --out "$GITHUB_STEP_SUMMARY"

# 5. Probe GOCACHEPROG / GOCACHE persistence across Depot CI jobs
gotia verify-cache --key "depot-canary-v1" --mode=get-or-init
```

## Library Usage

```go
package main

import (
	"fmt"
	"log"

	"github.com/ivanvanderbyl/gotia"
)

func main() {
	plan, err := gotia.BuildPlan(gotia.PlanOptions{
		BaseDir: "/tmp/base-worktree",
		HeadDir: ".",
		BaseRev: "origin/main",
		HeadRev: "HEAD",
	})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Print(gotia.RenderGoTestCLI(plan, false))
}
```
