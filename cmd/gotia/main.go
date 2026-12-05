//go:build go1.27

package main

import (
	"crypto/sha256"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/ivanvanderbyl/gotia"
	"github.com/ivanvanderbyl/gotia/internal/factcache"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "plan":
		err = runPlan(os.Args[2:])
	case "explain":
		err = runExplain(os.Args[2:])
	case "shadow-audit":
		err = runShadowAudit(os.Args[2:])
	case "verify-cache":
		err = runVerifyCache(os.Args[2:])
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "gotia %s: %v\n", os.Args[1], err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `Usage:
  gotia plan         [--base SHA] [--head SHA] [--base-dir DIR] [--head-dir DIR] [--coalesce] [--format gotest-lines|json] [--plan-out FILE]
  gotia explain      [--repo DIR] [--tests T1,T2] [--format text|json] <file:line>
  gotia shadow-audit --plan FILE --baseline-json FILE [--shadow-json FILE] [--baseline-time FILE] [--analysis-time FILE] [--exec-time FILE] [--out FILE] [--json-out FILE]
  gotia verify-cache --key NAME [--mode put|get|get-or-init]`)
}

func runPlan(args []string) error {
	fs := flag.NewFlagSet("plan", flag.ContinueOnError)
	baseRev := fs.String("base", "HEAD~1", "Base git revision")
	headRev := fs.String("head", "HEAD", "Head git revision")
	baseDir := fs.String("base-dir", "", "Path to checked-out base tree (if empty, creates temporary git worktree)")
	headDir := fs.String("head-dir", ".", "Path to checked-out head tree")
	coalesce := fs.Bool("coalesce", false, "Emit single-line go test arguments (omits -run if any package needs RUN_PACKAGE)")
	format := fs.String("format", "gotest-lines", "Stdout format: gotest-lines | json")
	planOut := fs.String("plan-out", "", "Optional file path to write machine-readable TestPlan JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}

	absHead, err := filepath.Abs(*headDir)
	if err != nil {
		return err
	}

	effectiveBaseDir := *baseDir
	if effectiveBaseDir == "" {
		tmpWT, cleanup, err := createTempWorktree(absHead, *baseRev)
		if err != nil {
			return fmt.Errorf("materialize base worktree (%s): %w", *baseRev, err)
		}
		defer cleanup()
		effectiveBaseDir = tmpWT
	}

	plan, err := gotia.BuildPlan(gotia.PlanOptions{
		BaseDir: effectiveBaseDir,
		HeadDir: absHead,
		BaseRev: *baseRev,
		HeadRev: *headRev,
	})
	if err != nil {
		return err
	}

	if *planOut != "" {
		if err := writeFormattedJSONFile(*planOut, plan); err != nil {
			return err
		}
	}

	switch *format {
	case "json":
		return writeFormattedJSONStdout(plan)
	case "gotest-lines":
		fmt.Print(gotia.RenderGoTestCLI(plan, *coalesce))
		return nil
	default:
		return fmt.Errorf("unknown --format %q", *format)
	}
}

func runExplain(args []string) error {
	fs := flag.NewFlagSet("explain", flag.ContinueOnError)
	repoDir := fs.String("repo", ".", "Repository root directory")
	testsCSV := fs.String("tests", "", "Optional comma-separated reaching tests (auto-discovered via VTA if empty)")
	format := fs.String("format", "text", "Output format: text | json")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("expected positional argument <file:line>")
	}

	relFile, lineStr, ok := splitFileLine(fs.Arg(0))
	if !ok {
		return fmt.Errorf("invalid <file:line> target %q", fs.Arg(0))
	}
	line, err := strconv.Atoi(lineStr)
	if err != nil || line <= 0 {
		return fmt.Errorf("invalid line number in %q", fs.Arg(0))
	}

	absRepo, err := filepath.Abs(*repoDir)
	if err != nil {
		return err
	}

	var explicitTests []string
	if strings.TrimSpace(*testsCSV) != "" {
		explicitTests = strings.Split(*testsCSV, ",")
	}

	report, err := gotia.ExplainLine(absRepo, relFile, line, explicitTests)
	if err != nil {
		return err
	}

	if *format == "json" {
		return writeFormattedJSONStdout(report)
	}
	fmt.Printf("[%s] %s:%d (%s)\n  Inputs: %v\n  Reaching Tests: %v\n  Finding: %s\n",
		report.Verdict, report.File, report.Line, report.Function,
		report.InfluencingInputs, report.ReachingTests, report.Finding)
	return nil
}

func runShadowAudit(args []string) error {
	fs := flag.NewFlagSet("shadow-audit", flag.ContinueOnError)
	planFile := fs.String("plan", "", "Path to gotia-plan.json")
	baseJSON := fs.String("baseline-json", "", "Path to baseline go test -json output")
	shadowJSON := fs.String("shadow-json", "", "Path to shadow go test -json output")
	baseTime := fs.String("baseline-time", "", "Path to baseline /usr/bin/time -v file")
	analTime := fs.String("analysis-time", "", "Path to gotia analysis /usr/bin/time -v file")
	execTime := fs.String("exec-time", "", "Path to shadow go test /usr/bin/time -v file")
	outPath := fs.String("out", "", "Optional path (e.g. $GITHUB_STEP_SUMMARY) for Markdown report")
	jsonOut := fs.String("json-out", "", "Optional path for structured ShadowAuditReport JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *planFile == "" || *baseJSON == "" {
		return errors.New("--plan and --baseline-json are required")
	}

	planBytes, err := os.ReadFile(*planFile)
	if err != nil {
		return err
	}
	var plan gotia.TestPlan
	if err := json.Unmarshal(planBytes, &plan); err != nil {
		return err
	}

	bJSON, err := os.ReadFile(*baseJSON)
	if err != nil {
		return err
	}
	sJSON, _ := os.ReadFile(*shadowJSON)
	bTimeTxt, _ := os.ReadFile(*baseTime)
	aTimeTxt, _ := os.ReadFile(*analTime)
	eTimeTxt, _ := os.ReadFile(*execTime)

	rep, err := gotia.EvaluateShadowRun(&plan, bJSON, sJSON, string(bTimeTxt), string(aTimeTxt), string(eTimeTxt))
	if err != nil {
		return err
	}

	md := gotia.RenderShadowMarkdown(rep)
	if *outPath != "" {
		if err := os.WriteFile(*outPath, []byte(md), 0o644); err != nil {
			return err
		}
	} else {
		fmt.Print(md)
	}
	if *jsonOut != "" {
		return writeFormattedJSONFile(*jsonOut, rep)
	}
	return nil
}

func runVerifyCache(args []string) error {
	fs := flag.NewFlagSet("verify-cache", flag.ContinueOnError)
	key := fs.String("key", "default-canary", "Probe key name")
	mode := fs.String("mode", "get-or-init", "Mode: put | get | get-or-init")
	if err := fs.Parse(args); err != nil {
		return err
	}

	store, err := factcache.Open()
	if err != nil {
		return err
	}
	defer store.Close()

	actionID := sha256.Sum256([]byte("gotia-canary:" + *key))
	type canaryPayload struct {
		Key     string `json:"key"`
		Backend string `json:"backend"`
	}

	switch *mode {
	case "put":
		if err := store.Put(actionID, canaryPayload{Key: *key, Backend: store.Backend}); err != nil {
			return err
		}
		fmt.Printf("PUT ok (backend=%s)\n", store.Backend)
	case "get":
		var got canaryPayload
		hit, err := store.Get(actionID, &got)
		if err != nil || !hit {
			return fmt.Errorf("MISS (backend=%s)", store.Backend)
		}
		fmt.Printf("HIT (backend=%s, origin_backend=%s)\n", store.Backend, got.Backend)
	case "get-or-init":
		var got canaryPayload
		hit, _ := store.Get(actionID, &got)
		if hit {
			fmt.Printf("PERSISTED_HIT (backend=%s, origin=%s)\n", store.Backend, got.Backend)
			return nil
		}
		if err := store.Put(actionID, canaryPayload{Key: *key, Backend: store.Backend}); err != nil {
			return err
		}
		fmt.Printf("COLD_INIT_WRITTEN (backend=%s)\n", store.Backend)
	default:
		return fmt.Errorf("unknown --mode %q", *mode)
	}
	return nil
}

func writeFormattedJSONFile(path string, val any) error {
	b, err := json.Marshal(val, json.Deterministic(true), jsontext.WithIndent("  "))
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o644)
}

func writeFormattedJSONStdout(val any) error {
	if err := json.MarshalWrite(os.Stdout, val, json.Deterministic(true), jsontext.WithIndent("  ")); err != nil {
		return err
	}
	_, err := os.Stdout.Write([]byte{'\n'})
	return err
}

func createTempWorktree(repoDir, rev string) (string, func(), error) {
	tmpDir, err := os.MkdirTemp("", "gotia-wt-*")
	if err != nil {
		return "", nil, err
	}
	cmd := exec.Command("git", "worktree", "add", "--detach", tmpDir, rev)
	cmd.Dir = repoDir
	if out, err := cmd.CombinedOutput(); err != nil {
		_ = os.RemoveAll(tmpDir)
		return "", nil, fmt.Errorf("%w: %s", err, string(out))
	}
	cleanup := func() {
		rm := exec.Command("git", "worktree", "remove", "--force", tmpDir)
		rm.Dir = repoDir
		_ = rm.Run()
		_ = os.RemoveAll(tmpDir)
	}
	return tmpDir, cleanup, nil
}

func splitFileLine(arg string) (string, string, bool) {
	filePart, linePart, ok := strings.CutLast(arg, ":")
	if !ok || filePart == "" || linePart == "" {
		return "", "", false
	}
	return filepath.Clean(filePart), linePart, true
}
