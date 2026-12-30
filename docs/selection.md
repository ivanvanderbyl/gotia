# What a change selects

Suppose `TestRefund` calls `Refund`, which calls `Total`, which calls `Fee`.
Editing `Fee` selects `TestRefund` even if the test lives in a different
package. A test of a different function in the same file can stay out of
the plan. The [`why` field in the plan](cli.md#read-a-plan) shows the chain.

gotia compares package-level declarations and follows references between
them. Every package on a chain must be linked into the test binary. If a
change affects how the binary starts, filtering individual tests won’t
help: gotia selects the entire package. **Full suite** means every test
in the package patterns you requested.

## Default selection rules

| Change | Tests selected |
|---|---|
| Comments or formatting in a Go file | Only the tests that read Go source from disk. |
| A function, method, type, variable or constant | The tests that refer to it, directly or through other declarations. |
| A method | Also the tests that call a method of the same name and signature through an interface, and the tests that convert a value of its type to an interface. |
| A declaration that package initialisation or `TestMain` depends on | Every test of each binary that links it. |
| A file matched by `//go:embed` | Tests that depend on embedded variables in the package. |
| Another asset in a package directory, such as `testdata/input.txt` | Every test of each binary that links the package. |
| A dependency version in `go.mod` | Every test of each binary that links a package of a changed module. |
| A package added to or removed from the dependencies of a test binary, when the package runs code at start-up | Every test of that binary. |
| The `go`, `toolchain`, `godebug` or `module` directive of `go.mod`, or a change to `go.work` or `go.work.sum` | The full suite. |
| A file outside every package directory that no rule covers | The full suite. |
| `.gotia.json`, `.gitattributes`, `AGENTS.md`, `CLAUDE.md` or a file under `.agents/` | No tests, unless a `full` or `map` rule matches the file. |

gotia treats a test as a source reader if it detects operations such as
parsing Go files, loading packages, running `go` or `git`, or naming a `.go`
file in test code. Even a comment change can affect these tests.

The plan can include extra tests. For example, gotia doesn’t know which
implementation an interface holds at runtime. It also widens selection for
packages that use cgo, assembly or `//go:linkname`.

## Configure files that are not Go source

If tests read files outside their own package, tell gotia which packages
read them. For example, a change to a migration affects every test binary
that links `example.com/shop/internal/testdb`, even if the SQL file lives
outside that package. Use `full` instead if you don’t know all the readers.

Put `.gotia.json` at the repository root, or pass `--config FILE` to
`plan` or `test`. A missing file means no custom rules.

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
| `ignore` | Skip a file you know cannot affect tests. |
| `map` | Select every test of each binary that links a listed package. Use import paths, not directories or `./...` patterns. |

`full` wins over every other rule. For ordinary assets, an explicit `ignore`
wins over `map`. A `map` rule overrides a built-in ignore and replaces the
default assumption about which package reads the file. If a mapped package
is unknown to the build, gotia selects the full suite.

An `ignore` rule cannot hide compiled Go source. A `map` rule for compiled
source adds to the tests selected by the analysis.

### Match paths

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

### Built-in ignores

By default gotia ignores:

- `.gotia.json` at the root of the repository.
- `.gitattributes` in any directory.
- `AGENTS.md` and `CLAUDE.md` in any directory, and every file under
  `.agents/` at the root. They hold guidance for coding agents.

Add a `full` or `map` rule if your tests depend on one of these files.
For example, `.gitattributes` can change the content Git checks out.
Git also omits ignored, untracked files from the comparison. A gotia rule
can’t bring those files back. Git still reports changes to tracked files.

Because a change to `.gotia.json` selects no tests, a pull request that adds
an `ignore` rule and also changes a file the rule matches runs no tests for
that file.

## Edit the config with `gotia config`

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

Review the diff before committing the file. To check a rule, change a
matching file and inspect `files` and `full_suite` in the
[JSON plan](cli.md#read-a-plan). A rule that selects the full suite can
end planning before gotia classifies the remaining files.

## When to run the full suite

gotia cannot detect changes to a running database, an external service,
an environment variable or the Go version installed on a runner. Run your
usual full test command when those inputs change. If a tracked file controls
the change, such as a CI workflow that sets environment variables, add a
`full` rule for it. Keep planning and testing on the same platform with the
same build tags, and [audit plans](diagnostics.md#audit-a-plan) before
relying on selection in CI.
