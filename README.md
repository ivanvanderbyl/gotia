# `gotia`: Go Test Impact Analysis

gotia (pronounced **GOH-shuh**) runs the Go tests a change can affect.
It follows references from changed code to individual test functions and
[Testify](https://github.com/stretchr/testify) suite methods, even across
packages. You can preview the selection before running anything.

```bash
gotia plan --base origin/main
gotia test --base origin/main -- -race -count=1
```

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/how-it-works-dark.png">
  <img src="docs/how-it-works-light.png" width="840" alt="Changing Fee selects TestFee, TestTotal and TestCheckoutSuite/TestRefund through calls from Total and Refund. Unrelated tests stay out of the plan.">
</picture>

## Install

Use Go 1.27 or later to build the CLI. Put your Go bin directory on `PATH`
(`go env GOBIN`, or `$(go env GOPATH)/bin` when `GOBIN` is empty).

```bash
go install github.com/ivanvanderbyl/gotia/cmd/gotia@latest
gotia help
```

For CI, pin a [release](https://github.com/ivanvanderbyl/gotia/releases).
The [GitHub Action](docs/github-actions.md) builds gotia separately, so
your project can use an older Go toolchain.

## Try it locally

From a Go module in a Git checkout, compare your uncommitted edits with
`HEAD`, or include your branch’s commits by naming its target branch:

```bash
gotia plan --base HEAD
gotia test --base origin/main
```

The default package pattern is `./...`. A plan prints one line of
`go test` arguments per invocation. For example, a change to the shipping
threshold might select two tests and leave the stock check alone:

```text
-run=^(TestLargeOrder|TestSmallOrder)$ example.com/shop
```

An empty plan runs nothing. If analysis fails, gotia runs the full suite
for the requested packages by default. Use `--strict` to stop on that
error instead. The summary and the reason for a fallback go to stderr.

**[Try the worked example](docs/README.md)** to reproduce this selection
and find a missing boundary test in a temporary repository.

## Run as a GitHub Action

After checkout and Go setup, add this step to your test job:

```yaml
- uses: ivanvanderbyl/gotia@v0.1.12
  with:
    test: true
```

On pull requests, the action selects tests against the base commit.
On pushes without an explicit base, it runs the full suite. Omit `test`
and `test-flags` to **plan only**. See the [complete workflow and inputs](docs/github-actions.md)
or [split a plan across jobs](docs/sharding.md).

Before replacing a full CI run, [audit the plan against the full suite](docs/diagnostics.md#audit-a-plan).
gotia can’t see a database change or a new environment variable outside
the checkout. [Configure shared files](docs/selection.md) such as migrations
and run the full suite when external inputs change.

## Commands

| To do this | Use |
|---|---|
| Run the affected tests with your usual Go flags | [`gotia test`](docs/cli.md#run-selected-tests) |
| Preview a change or save the reasons for selection | [`gotia plan`](docs/cli.md#read-a-plan) |
| Describe a saved plan in Markdown or GitHub check output | [`gotia report`](docs/cli.md#report-a-plan) |
| Run a subset of the plan by package | [`gotia shard`](docs/sharding.md) |
| Set rules for files outside Go source | [`gotia config`](docs/selection.md#edit-the-config-with-gotia-config) |
| Find failures that a plan would have missed | [`gotia audit`](docs/diagnostics.md#audit-a-plan) |
| Check the reference graph against coverage | [`gotia verify`](docs/diagnostics.md#verify-the-reference-graph) |
| Find branches and boundaries your tests miss | [`gotia explain`](docs/diagnostics.md#explain-a-function) |
| Compare test cases and the regressions they detect | [`gotia redundant`](docs/redundant.md) |

Run `gotia <command> -h` for flags, or `gotia config <verb> -h` for config
commands. To integrate directly, see the [Go library guide](docs/library.md).

## Contributing

See [Contributing](CONTRIBUTING.md) for bug reports, tests and pull requests.
gotia uses the [Apache License 2.0](LICENSE).
