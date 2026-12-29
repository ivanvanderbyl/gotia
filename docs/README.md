# Your first test plan

Change one comparison, see which tests gotia selects, then find a case
those tests miss. The example uses a temporary Git repository with three
tests in **one package**. You can follow it without changing your project.

If you already have a change to test, go straight to
[running selected tests](cli.md) or [setting up GitHub Actions](github-actions.md).

## Make a passing baseline

Install [gotia](../README.md#install) and use a shell with Git and Go on
`PATH`. Run the commands in the same shell. Git needs a name and email for
the local commit.

```bash
demo=$(mktemp -d)
cd "$demo" || exit 1
git init -q -b demo
go mod init example.com/shop

cat > shipping.go <<'EOF'
package shop

func FreeShipping(items int) bool {
    if items > 3 {
        return true
    }
    return false
}

func InStock(count int) bool { return count > 0 }
EOF

cat > shipping_test.go <<'EOF'
package shop

import "testing"

func TestLargeOrder(t *testing.T) {
    if !FreeShipping(4) { t.Fatal("expected free shipping") }
}

func TestSmallOrder(t *testing.T) {
    if FreeShipping(2) { t.Fatal("expected a shipping charge") }
}

func TestInStock(t *testing.T) {
    if !InStock(1) { t.Fatal("expected stock") }
}
EOF

gofmt -w shipping*.go
go test ./...
git add go.mod shipping.go shipping_test.go
git commit -qm 'Add shipping and stock checks'
```

`gotia plan --base HEAD` now prints no test arguments. The files on disk
match the commit you just made.

## Change the shipping threshold

Orders of exactly three items should now qualify for free shipping.
Replace `>` with `>=` and ask gotia to compare the working tree with `HEAD`:

```bash
git show HEAD:shipping.go | sed 's/items > 3/items >= 3/' > shipping.go
gotia plan --base HEAD --strict --json "$demo/.git/plan.json"
```

The summary goes to standard error. Standard output contains one line:

```text
-run=^(TestLargeOrder|TestSmallOrder)$ example.com/shop
```

Both order tests call `FreeShipping`. `TestInStock` only calls `InStock`,
so it stays out of the plan even though both functions live in the same
file. The JSON file goes inside Git’s metadata directory so it won’t count
as another changed file.

```bash
gotia report --plan "$demo/.git/plan.json"
gotia test --base HEAD -- -v -count=1
```

The report names the changed declaration. The verbose test output shows
both order tests passing. Would they also pass if you undid the change?

## Check the missing case

```bash
gotia explain shipping.go:4
```

Look for `boundary-not-exercised`. The tests try two and four items.
They take both branches, but neither can tell `>` from `>=`.

```bash
cat >> shipping_test.go <<'EOF'

func TestThreeItems(t *testing.T) {
    if !FreeShipping(3) { t.Fatal("three items should ship free") }
}
EOF
gofmt -w shipping_test.go
gotia test --base HEAD -- -v -count=1
gotia explain --mutate shipping.go:4
```

The plan now includes `TestThreeItems`. The boundary finding disappears,
and the new test fails when gotia temporarily changes `>=` back to `>`.
The mutation runs against a build overlay. Your source still says `>=`.

## Use gotia in your repository

Return to your project with `cd -`. Replace `HEAD` with `origin/main` to
include commits on your branch as well as local edits. Use the name of
your actual target branch if it differs.

| Task | Guide |
|---|---|
| Choose a base, read plan JSON or diagnose a full run | [Plan, test and report](cli.md) |
| Account for migrations, fixtures and build settings | [Selection rules and configuration](selection.md) |
| Compare a plan with a full run or find gaps in a function | [Audit, verify and explain](diagnostics.md) |
| Compare individual tests and table rows | [Review overlapping cases](redundant.md) |
| Run on pull requests and reuse a passing commit | [GitHub Actions](github-actions.md) |
| Distribute tests across jobs | [Sharding and Depot CI](sharding.md) |
| Build a plan from a Go program | [Go library](library.md) |
