# Contributing

Bug reports and pull requests are welcome.

For substantial changes, open an issue first so we can agree on the
approach. Small fixes can go straight to a pull request.

## Bug reports

Include the gotia version, the Go version, the command you ran and the
summary that gotia printed to standard error. A minimal repository that
reproduces the problem helps most.

If gotia left out a test that a change affects, say which test and which
change. Save the plan with the same base, package patterns and build tags
as the failing run. For example, for a branch targeting `origin/main`:

```bash
out=$(mktemp -d)
gotia plan --base origin/main --strict --json "$out/plan.json"
```

If planning succeeds, include the plan and any relevant
[`audit` or `verify` output](docs/diagnostics.md). If it fails, include
the error instead. Remove credentials and private code from attachments.

## Pull requests

- Explain the problem and how your change fixes it.
- Keep changes focused.
- Add or update tests when behaviour changes. A change to which tests gotia
  selects needs a case in
  [internal/plan/plan_test.go](internal/plan/plan_test.go).
- Keep the rule that gotia may select too many tests, but not too few. When
  the analysis cannot decide, it selects more tests.
- Use the Go version specified in [go.mod](go.mod) and format Go code with
  `gofmt`.
- Run `go vet ./...` and `go test ./...` before submitting. The tests build
  and run a fixture module, which takes a few minutes. `go test -short ./...`
  skips the slowest of them. Say which checks you could not run.
- Update the relevant [guide](docs/README.md#use-gotia-in-your-repository)
  when a command, flag or action input or output changes. Keep the
  [README](README.md) examples and command list in sync.
- Do not include credentials, private data, or confidential material.

CI tests the examples even on documentation-only changes. To run the same
check on Linux, use `python3 scripts/test-docs.py` with Go, Git, Bash and
`jq` on `PATH`. The script runs commands from the Markdown in temporary
repositories and lints the workflow examples. When you add a code block,
update [the documentation tests](scripts/test-docs.py) to check its result.

CI checks the formatting, runs `go vet`, and runs the tests that gotia
selects for the pull request with the race detector. It also runs the GitHub
Action of this repository on the pull request. If you add a file that is not
Go source, say what a change to it means in [.gotia.json](.gotia.json).
Without a rule, a change to such a file can run every test.

Every pull request merged into `main` is released with the next patch
version, so a pull request must leave `main` ready to release.

## Licence and permission

By submitting a contribution for inclusion in this project, you agree
to license it under the [Apache License 2.0](LICENSE), without additional
terms.

You confirm that you have the right to submit the contribution under
that licence, including any required permission from your employer or
another copyright owner.

If your contribution includes third-party material, identify its source
and licence in the pull request, and preserve applicable copyright and
licence notices.

You retain ownership of your contributions. No copyright assignment
or separate contributor licence agreement is required.
