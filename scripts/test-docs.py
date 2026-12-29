#!/usr/bin/env python3
"""Run the examples in README.md, CONTRIBUTING.md and docs in temporary checkouts."""

import json
import os
import re
import shutil
import subprocess
import tempfile
import textwrap
from pathlib import Path

root = Path(__file__).resolve().parents[1]
examples = {}
for path in [root / "README.md", root / "CONTRIBUTING.md", *root.glob("docs/*.md")]:
    for lang, body in re.findall(
        r"^```(\w+)\n(.*?)^```$", path.read_text(), re.MULTILINE | re.DOTALL
    ):
        examples.setdefault((str(path.relative_to(root)), lang), []).append(body)


def blocks(doc, lang="bash"):
    return examples.pop((doc, lang))


def run(directory, script, **env):
    result = subprocess.run(
        ["bash", "-euo", "pipefail", "-c", script],
        cwd=directory,
        env=environment | env,
        text=True,
        capture_output=True,
        check=False,
    )
    if result.returncode:
        raise SystemExit(
            f"{directory}: exit {result.returncode}\n{script}\n{result.stdout}{result.stderr}"
        )
    return result.stdout


def output_dir(directory, script):
    return Path(run(directory, script + 'echo "$out"').splitlines()[-1])


def console(directory, example):
    command, expected = example.split("\n", 1)
    actual = run(directory, command.removeprefix("$ "))
    assert actual == expected, f"{command}\nExpected:\n{expected}Got:\n{actual}"


def shipping(tmp):
    print("README and shipping tutorial", flush=True)
    quickstart, install, local = blocks("README.md")
    # Check the published installation, then test the CLI built from this checkout.
    run(tmp, install)
    run(root, 'go build -o "$GOBIN/gotia" ./cmd/gotia')
    setup, change, test, explain, add_case = blocks("docs/README.md")
    demo = Path(run(tmp, setup + 'echo "$demo"').splitlines()[-1])
    run(demo, "git update-ref refs/remotes/origin/main HEAD")
    cli = (root / "docs/cli.md").read_text()
    head_plan, branch, exact, directories = re.findall(r"\| `(gotia plan [^`]+)` \|", cli)
    assert not run(demo, head_plan)
    (expected,) = blocks("docs/README.md", "text")
    (readme,) = blocks("README.md", "text")
    plan = run(demo, change, demo=demo)
    assert plan == expected == readme, plan
    for script in (quickstart, local):
        output = run(demo, script)
        assert output.startswith(plan) and "example.com/shop\t" in output, output
    output = run(demo, test, demo=demo)
    assert "FreeShipping" in output and re.findall(r"=== RUN\s+(\w+)", output) == [
        "TestLargeOrder",
        "TestSmallOrder",
    ], output
    assert "--- PASS: TestLargeOrder" in run(demo, verbose)

    print("Plans, job summaries and check output", flush=True)
    (bug_report,) = blocks("CONTRIBUTING.md")
    (reason,) = blocks("docs/cli.md", "json")
    for script in (bug_report, save_plan):
        out = output_dir(demo, script)
        assert (out / "plan.json").is_file(), f"No plan.json from:\n{script}"
        saved = json.loads((out / "plan.json").read_text())
        assert json.loads(reason) in saved["packages"][0]["tests"], saved
    summary = tmp / "summary.md"
    run(demo, report, out=out, GITHUB_STEP_SUMMARY=summary)
    head = run(demo, "git rev-parse HEAD").strip()
    # Capture the request body instead of publishing a check on GitHub.
    gh = 'gh() { test "$*" = "api repos/example/shop/check-runs --input -"; cat; }\n'
    request = json.loads(
        run(demo, gh + publish, out=out, HEAD_SHA=head, GITHUB_REPOSITORY="example/shop")
    )
    assert request["head_sha"] == head and request["name"] == "gotia", request
    assert request["status"] == "completed" and request["conclusion"] == "neutral", request
    for field in ("title", "summary", "text"):
        value = request["output"][field]
        assert value and value in summary.read_text(), field

    print("Go library example against the release and the checkout", flush=True)
    library = tmp / "library"
    library.mkdir()
    init, execute = blocks("docs/library.md")
    (program,) = blocks("docs/library.md", "go")
    run(library, init)
    (library / "main.go").write_text(program)
    assert run(library, execute, demo=demo) == plan
    run(
        library,
        'go mod edit -replace "github.com/ivanvanderbyl/gotia=$ROOT"; go mod tidy',
        ROOT=root,
    )
    assert run(library, execute, demo=demo) == plan

    print("Diagnostics and redundant cases", flush=True)
    audit, verify, mutate = blocks("docs/diagnostics.md")
    (caught,) = blocks("docs/diagnostics.md", "text")
    assert "boundary-not-exercised" in run(demo, explain)
    output = run(demo, add_case)
    assert "--- PASS: TestThreeItems" in output and "boundary-not-exercised" not in output, output
    assert caught in output and caught in run(demo, mutate), caught
    run(demo, audit)
    coverage = json.loads(run(demo, verify + 'cat "$out/verify.json"'))
    assert coverage["runs"] == 4 and coverage["skipped"] == 0, coverage
    compare, cover = blocks("docs/redundant.md")
    assert "mutants killed" in run(demo, compare)
    assert "TestThreeItems" in json.loads(run(demo, cover))["suggested_cover"]

    print("Git comparisons and directory mode", flush=True)
    run(
        demo,
        "git commit -qam Shipping; git clone -q --bare . ../origin; git remote add origin ../origin",
    )
    passing = run(demo, "git rev-parse HEAD").strip()
    run(demo, "sed -i 's/count > 0/count >= 1/' shipping.go; git commit -qam Stock")
    (fetch,) = re.findall(r"`(git fetch [^`]+)`", cli)
    output = run(demo, fetch + "\n" + since, LAST_PASSING_COMMIT=passing)
    assert output == "-run=^(TestInStock)$ example.com/shop\n", output
    cumulative = run(demo, branch)
    assert "TestLargeOrder" in cumulative and "TestInStock" in cumulative, cumulative
    assert run(demo, exact) == cumulative
    run(
        demo,
        "mkdir ../before ../after; git archive HEAD^ | tar -xC ../before; git archive HEAD | tar -xC ../after",
    )
    assert run(demo, directories) == output


def shop(tmp):
    print("Multi-package plans and configuration", flush=True)
    repo = tmp / "services/shop"
    shutil.copytree(root / "testdata/action", repo)
    (repo / "fee/total_test.go").write_text("""package fee
import "testing"
func TestTotal(t *testing.T) { if Fee(500) <= 0 { t.Fail() } }
""")
    (repo / "checkout/refund_test.go").write_text("""package checkout
import ("testing"; "example.com/shop/fee"; "github.com/stretchr/testify/suite")
type CheckoutSuite struct { suite.Suite }
func (s *CheckoutSuite) TestRefund() { if fee.Fee(500) <= 0 { s.T().Fail() } }
func TestCheckoutSuite(t *testing.T) { suite.Run(t, new(CheckoutSuite)) }
""")
    for pkg in ("boot", "internal/config", "internal/testdb", "cmd/server"):
        (repo / pkg).mkdir(parents=True)
        (repo / pkg / "value_test.go").write_text(
            'package shop\nimport "testing"\nfunc TestValue(t *testing.T) {}\n'
        )
    (repo / "internal/config/race_test.go").write_text("""//go:build integration && race

package shop
import "testing"
func TestIntegration(t *testing.T) {}
""")
    run(
        repo,
        """git init -qb demo
go get github.com/stretchr/testify/suite@v1.12.1
git add .
git commit -qm Baseline
git update-ref refs/remotes/origin/main HEAD""",
    )

    (config,) = blocks("docs/selection.md", "json")
    (changes,) = blocks("docs/selection.md", "console")
    (edit,) = blocks("docs/selection.md")
    file = repo / ".gotia.json"
    file.write_text(config)
    run(repo, "mkdir docs migrations; touch docs/page.md migrations/create.sql")
    assert run(repo, "gotia plan --base HEAD") == "example.com/shop/internal/testdb\n"
    file.unlink()
    console(repo, changes)
    file.unlink()
    run(repo, edit)
    assert json.loads(file.read_text()) == dict(json.loads(config), ignore=["/README.md"])
    run(repo, "rm docs/page.md migrations/create.sql; touch internal/config/data.txt")
    assert "TestIntegration" in run(repo, tagged, GOFLAGS="-v")
    run(repo, "touch cmd/server/data.txt; sed -i 's|amount / 100|amount / 50|' fee/fee.go")
    (cli_plan,) = blocks("docs/cli.md", "console")
    console(repo, cli_plan)
    assert "TestCheckoutSuite/TestRefund" in run(tmp, nested, GOFLAGS="-v")

    print("Local shards and GitHub matrix", flush=True)
    split, execute, outputs = blocks("docs/sharding.md")
    out = output_dir(repo, split)
    output = run(repo, execute, out=out)
    packages = re.findall(r"^ok\s+(\S+)", output, re.MULTILINE)
    candidates = (out / "candidates.txt").read_text().splitlines()
    assert len(set(packages)) == 4 and sorted(packages) == sorted(candidates), output
    step = tmp / "step"
    run(repo, outputs, RUNNER_TEMP=tmp, GITHUB_OUTPUT=step)
    assert "shard-count=1" in step.read_text().splitlines()
    run(repo, "rm cmd/server/data.txt internal/config/data.txt; touch boot/data.txt")
    args_file = tmp / "args.txt"
    args_file.write_text(
        run(
            repo,
            'gotia plan --base origin/main --shards 2 --github-output "$GITHUB_OUTPUT"',
            GITHUB_OUTPUT=tmp / "matrix",
        )
    )
    (sample,) = blocks("docs/sharding.md", "json")
    actual = dict(line.split("=", 1) for line in (tmp / "matrix").read_text().splitlines())
    assert json.loads(actual["matrix"]) == json.loads(sample), actual["matrix"]

    print("GitHub Actions and Depot workflow examples", flush=True)
    (readme,) = blocks("README.md", "yaml")
    regular, external, incremental = blocks("docs/github-actions.md", "yaml")
    matrix, depot = blocks("docs/sharding.md", "yaml")
    (from_file,) = re.findall(r"- run: (xargs .+)", external)
    (from_matrix,) = re.findall(r"- run: (xargs .+)", matrix)
    output = run(repo, from_file, ARGS_FILE=args_file, GOFLAGS="-v")
    shards = [
        run(repo, from_matrix, ARGS=item["args"], GOFLAGS="-v")
        for item in json.loads(sample)["include"]
    ]
    for result in (output, "".join(shards)):
        tests = re.findall(r"=== RUN\s+(\S+)", result)
        assert sorted(tests) == [
            "TestCheckoutSuite",
            "TestCheckoutSuite/TestRefund",
            "TestFee",
            "TestTotal",
            "TestValue",
        ], result

    # Lint the two step fragments in the same job as the complete example.
    prefix = regular.removesuffix(textwrap.indent(readme, "      "))
    assert prefix != regular, "The README action step differs from the workflow"
    for name, body in {
        "regular": regular,
        "external": prefix + textwrap.indent(external, "      "),
        "incremental": incremental,
        "matrix": matrix,
        "depot": depot,
    }.items():
        (tmp / f"{name}.yml").write_text(body)
    (tmp / "actionlint.yaml").write_text("self-hosted-runner:\n  labels: [depot-ubuntu-24.04]\n")
    run(
        tmp,
        "go run github.com/rhysd/actionlint/cmd/actionlint@v1.7.9 -config-file actionlint.yaml *.yml",
    )


with tempfile.TemporaryDirectory() as work:
    tmp = Path(work)
    environment = dict(
        PATH=f"{tmp}/bin:{os.environ['PATH']}",
        HOME=tmp,
        TMPDIR=tmp,
        GOBIN=tmp / "bin",
        GOWORK="off",
        GIT_CONFIG_NOSYSTEM="1",
        GIT_AUTHOR_NAME="test",
        GIT_COMMITTER_NAME="test",
        GIT_AUTHOR_EMAIL="test@example.com",
        GIT_COMMITTER_EMAIL="test@example.com",
        **json.loads(subprocess.check_output(["go", "env", "-json", "GOCACHE", "GOMODCACHE"])),
    )
    test_commands, save_plan, since, report, publish = blocks("docs/cli.md")
    verbose, tagged, nested = test_commands.splitlines()
    shipping(tmp)
    shop(tmp)
    assert not examples, f"Untested documentation examples: {list(examples)}"
