//go:build go1.27

package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// callLog names the file that this binary appends its arguments to when
// runLines runs it as a command.
const callLog = "GOTIA_TEST_CALL_LOG"

func TestMain(m *testing.M) {
	name := os.Getenv(callLog)
	if name == "" {
		os.Exit(m.Run())
	}
	// A relative name puts the file in the directory the command ran in.
	f, err := os.OpenFile(name, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		os.Exit(3)
	}
	if _, err := f.WriteString(strings.Join(os.Args[1:], " ") + "\n"); err != nil {
		os.Exit(3)
	}
	if err := f.Close(); err != nil {
		os.Exit(3)
	}
	if slices.Contains(os.Args[1:], "fail") {
		os.Exit(1)
	}
	os.Exit(0)
}

func TestRunLinesRunsEveryLineAfterAFailure(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	t.Setenv(callLog, "calls.log")

	status, err := runLines([]string{self, "-count=1"}, []string{"fail pkg/a", "-run=^TestB$ pkg/b pkg/c"}, dir)
	if err != nil {
		t.Fatal(err)
	}

	if status != 1 {
		t.Errorf("status = %d, want 1 because the first invocation failed", status)
	}
	calls, err := os.ReadFile(filepath.Join(dir, "calls.log"))
	if err != nil {
		t.Fatal(err)
	}
	if want := "-count=1 fail pkg/a\n-count=1 -run=^TestB$ pkg/b pkg/c\n"; string(calls) != want {
		t.Errorf("invocations:\n%swant:\n%s", calls, want)
	}
}

func TestRedundantCommand(t *testing.T) {
	dir := t.TempDir()
	for path, body := range map[string]string{
		"go.mod":    "module demo\n\ngo 1.27\n",
		"double.go": "package demo\nfunc Double(x int)int{return 2*x}\n",
		"double_test.go": `package demo
import "testing"
func TestOriginal(t *testing.T){if Double(2)!=4{t.Fail()}}
func TestRepeat(t *testing.T){if Double(2)!=4{t.Fail()}}
`,
	} {
		if err := os.WriteFile(filepath.Join(dir, path), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	report := filepath.Join(t.TempDir(), "report.json")
	if code := runRedundant([]string{"-C", dir, "--json", report, "-q", "./..."}); code != 0 {
		t.Fatalf("exit %d", code)
	}
	data, err := os.ReadFile(report)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"covered_by": "TestOriginal"`) || !strings.Contains(string(data), `"classification": "duplicate"`) {
		t.Errorf("unexpected report: %s", data)
	}
	if code := runRedundant([]string{"-C", dir, "--max-tests", "-1"}); code != 2 {
		t.Fatalf("negative limit exited %d", code)
	}
}
