//go:build go1.27

package gotia_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ivanvanderbyl/gotia"
)

// A pull request changes Fee and passes its tests, then a second push
// changes Flat. Planned since the first push, the second runs only the test
// of Flat, where the whole pull request runs the tests of both.
func TestBuildPlanSince(t *testing.T) {
	if testing.Short() {
		t.Skip("loads and indexes a module in a git checkout")
	}
	dir := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	fee := func(fee, flat string) string {
		return "package fee\n\nfunc Fee(amount int) int { return " + fee + " }\n\nfunc Flat() int { return " + flat + " }\n"
	}
	git("init", "--quiet", "--initial-branch=main")
	write("go.mod", "module example.com/shop\n\ngo 1.21\n")
	write("fee.go", fee("amount / 10", "5"))
	write("fee_test.go", `package fee

import "testing"

func TestFee(t *testing.T) {
	if Fee(100) != 10 {
		t.Fatal("fee")
	}
}

func TestFlat(t *testing.T) {
	if Flat() != 5 {
		t.Fatal("flat")
	}
}
`)
	git("add", ".")
	git("commit", "--quiet", "-m", "base")
	git("checkout", "--quiet", "-b", "feature")
	write("fee.go", fee("amount / 20", "5"))
	git("commit", "--quiet", "-am", "first push")
	firstPush := git("rev-parse", "HEAD")
	write("fee.go", fee("amount / 20", "6"))
	git("commit", "--quiet", "-am", "second push")

	selected := func(t *testing.T, since string) (string, *gotia.Plan) {
		t.Helper()
		p, err := gotia.BuildPlan(gotia.Options{Dir: dir, Base: "main", Since: since, CacheDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(p.Lines(false), "\n"), p
	}
	const whole = "-run=^(TestFee|TestFlat)$ example.com/shop"

	if got, _ := selected(t, ""); got != whole {
		t.Fatalf("the whole pull request selects %q, want %q", got, whole)
	}
	t.Run("since the first push", func(t *testing.T) {
		got, p := selected(t, firstPush)
		if want := "-run=^(TestFlat)$ example.com/shop"; got != want {
			t.Errorf("selected %q, want %q", got, want)
		}
		if p.Since == nil || p.Since.Revision != firstPush || p.Since.Skipped != "" {
			t.Errorf("the plan does not record the revision it was narrowed to: %+v", p.Since)
		}
	})
	t.Run("since a revision that the checkout does not have", func(t *testing.T) {
		got, p := selected(t, "0123456789012345678901234567890123456789")
		if got != whole {
			t.Errorf("selected %q, want the plan of the whole pull request, %q", got, whole)
		}
		if p.Since == nil || p.Since.Skipped == "" {
			t.Errorf("the plan does not say why it was not narrowed: %+v", p.Since)
		}
	})
}

func TestRedundantBaseKeepsUnchangedPeers(t *testing.T) {
	if testing.Short() {
		t.Skip("indexes a checkout and builds a test binary")
	}
	dir := t.TempDir()
	write := func(name, src string) {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(src), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module fix\n\ngo 1.27\n")
	for _, pkg := range []string{"one", "two"} {
		write(pkg+"/calc.go", "package calc\nfunc Add(x int)int{return x+1}\n")
		write(pkg+"/calc_test.go", "package calc\nimport \"testing\"\nfunc TestOriginal(t *testing.T){if Add(2)!=3{t.Fail()}}\n")
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "."}, {"-c", "user.name=test", "-c", "user.email=test@example.org", "-c", "commit.gpgsign=false", "commit", "-qm", "base"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, b)
		}
	}
	opts := gotia.RedundantOptions{Options: gotia.Options{Dir: dir, Base: "HEAD", CacheDir: t.TempDir()}}
	r, err := gotia.Redundant(opts)
	if err != nil || len(r.Packages) != 0 {
		t.Fatalf("clean checkout: %+v %v", r, err)
	}
	write("one/extra_test.go", "package calc\nimport \"testing\"\nfunc TestAdded(t *testing.T){if Add(2)!=3{t.Fail()}}\n")
	r, err = gotia.Redundant(opts)
	if err != nil {
		t.Fatal(err)
	}
	if r.Base == "" || r.Head == "" || len(r.Packages) != 1 || r.Packages[0].Package != "fix/one" || len(r.Packages[0].Cases) != 2 {
		t.Fatalf("unexpected scope: %+v", r)
	}
	c := r.Packages[0].Cases[1]
	if c.Name != "TestAdded" || c.Change != "added" || c.CoveredBy != "TestOriginal" || c.Class != "duplicate" {
		t.Fatalf("changed case: %+v", c)
	}
}
