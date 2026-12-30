# Split a test plan across jobs

Plan once, then give each job a different set of packages. A shard is one
of those sets. Use the [GitHub Actions matrix](#shard-with-a-job-matrix)
to balance by package count, or [Depot CI](#shard-by-timings-on-depot-ci)
to balance by previous run times. Neither splits a single slow package.

## Try a two-way split locally

`--candidates` writes one package per line. This example assigns alternating
lines to two shards and prints the `go test` arguments for each. Run it on
a branch that changes Go code, from the directory where you normally run
`go test ./...`.

```bash
out=$(mktemp -d)
gotia plan --base origin/main --json "$out/plan.json" \
  --candidates "$out/candidates.txt" > /dev/null
awk 'NR % 2 == 1' "$out/candidates.txt" > "$out/first.txt"
awk 'NR % 2 == 0' "$out/candidates.txt" > "$out/second.txt"
for shard in first second; do
  gotia shard --plan "$out/plan.json" --packages "$out/$shard.txt" --strict
done
```

To run a shard, append the command after `--`. gotia adds the arguments
for each invocation, including any `-run` filter. If you planned with
`--tags`, include the same `-tags` in the test command.

```bash
gotia shard --plan "$out/plan.json" --packages "$out/first.txt" --strict -- go test -count=1
gotia shard --plan "$out/plan.json" --strict -- go test -count=1 < "$out/second.txt"
```

An empty shard runs nothing. If any invocation fails, `shard` exits 1.
Use the same plan and candidates on all workers, and assign each candidate
**exactly once**. `shard --strict` rejects extra packages in a selective
plan before it runs anything. It cannot detect a package missing from every
shard or a package assigned twice. Without `--strict`, gotia drops extra
packages from a selective plan.

For a full-suite plan, `shard` trusts the supplied list and runs each
package in full, even with `--strict`. If analysis fails, `plan` with
`--candidates` and `--json` writes a full-suite plan by default. If `go list`
also fails, the candidates file contains the original patterns together
on one line. Stop the job if planning exits nonzero.

## Choose the number of shards

In a GitHub Actions workflow, add `--github-output "$GITHUB_OUTPUT"` to
`gotia plan` to write step outputs. Later jobs can read the shard count
and matrix without parsing the plan:

```bash
gotia plan --base origin/main --json "$RUNNER_TEMP/plan.json" \
  --candidates "$RUNNER_TEMP/candidates.txt" \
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

The [GitHub Action](github-actions.md#inputs) accepts `shards` and
`shard-size` as inputs. Omit `test` and `test-flags` in the planning job
or the tests will also run there.

## Shard with a job matrix

With `shards` above 0, the `matrix` output is a job matrix for
`strategy.matrix`. Each entry has the `go test` argument lines of one shard:

```json
{"include": [
  {"shard": 0, "args": "example.com/shop/boot\n-run=^(TestFee|TestTotal)$ example.com/shop/fee"},
  {"shard": 1, "args": "-run=^TestCheckoutSuite$/^(TestRefund)$ example.com/shop/checkout"}
]}
```

Save this workflow under `.github/workflows/`. The test jobs need Go and a
checkout of the same revision, but neither gotia nor the saved plan:

```yaml
name: Go test shards
on: pull_request

permissions:
  contents: read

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
        uses: ivanvanderbyl/gotia@v0.1.12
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

## Shard by timings on Depot CI

In [Depot CI](https://depot.dev/docs/ci/how-to-guides/split-tests), save
this workflow under `.depot/workflows/`. Depot CI authenticates the job
automatically. The `depot tests split` and `depot tests report` commands
won’t work in a local shell. To try sharding locally, use the
[two-way split](#try-a-two-way-split-locally).

The planning job uploads the plan and candidates together. Every shard
calls `depot tests split` with the same file and total, then reports a JUnit
file from `gotestsum`. Depot uses the package import paths in the JUnit
`classname` field to match timings.

```yaml
name: Go tests by timing
on: pull_request

permissions:
  contents: read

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
        uses: ivanvanderbyl/gotia@v0.1.12
        with:
          shards: 4
      - uses: actions/upload-artifact@v4
        with:
          name: gotia-plan
          if-no-files-found: error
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
      - name: Install test tools
        env:
          GOTOOLCHAIN: auto
          GOBIN: ${{ runner.temp }}/bin
        run: |
          go install github.com/ivanvanderbyl/gotia/cmd/gotia@v0.1.12
          go install gotest.tools/gotestsum@v1.13.0
          echo "$GOBIN" >> "$GITHUB_PATH"
      - run: |
          depot tests split --candidates-file "$RUNNER_TEMP/gotia/candidates.txt" \
            --candidate-type classname --timings-type classname \
            --index "$INDEX" --total "$TOTAL" > "$RUNNER_TEMP/shard.txt"
          gotestsum --junitfile "$RUNNER_TEMP/junit.xml" --raw-command -- \
            gotia shard --plan "$RUNNER_TEMP/gotia/plan.json" --packages "$RUNNER_TEMP/shard.txt" --strict \
            -- go test -json -timeout=4m
        env:
          INDEX: ${{ matrix.shard }}
          TOTAL: ${{ needs.plan.outputs.shards }}
      - if: always()
        run: |
          if [ -f "$RUNNER_TEMP/junit.xml" ]; then
            depot tests report "$RUNNER_TEMP/junit.xml"
          fi
```
