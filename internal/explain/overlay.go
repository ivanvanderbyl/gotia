//go:build go1.27

package explain

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ivanvanderbyl/gotia/internal/model"
	"github.com/ivanvanderbyl/gotia/internal/testjson"
)

const sentinelTestName = "TestGotiaOverlayLeakSentinel"

type overlayJSON struct {
	Replace map[string]string `json:"Replace"`
}

type ProbeResult struct {
	Observations  map[string]int
	BaselineLeaks int
	Elapsed       time.Duration
}

type MutantSpec struct {
	Desc       string
	MutatedSrc []byte
}

const sentinelTemplate = `package %s

import (
	"bytes"
	"os"
	"runtime"
	"runtime/pprof"
	"strconv"
	"strings"
	"testing"
)

func ` + sentinelTestName + `(t *testing.T) {
	prof := pprof.Lookup("goroutineleak")
	runtime.Gosched()
	var buf bytes.Buffer
	if err := prof.WriteTo(&buf, 2); err != nil {
		t.Fatalf("goroutineleak WriteTo: %%v", err)
	}
	dump := buf.String()
	leakedCount := strings.Count(dump, "(leaked)]")
	base, _ := strconv.Atoi(os.Getenv("GOTIA_BASELINE_LEAKS"))

	if out := os.Getenv("GOTIA_RECORD_BASELINE_LEAKS"); out != "" {
		_ = os.WriteFile(out, []byte(strconv.Itoa(leakedCount)), 0o644)
		return
	}
	if leakedCount > base {
		t.Errorf("%s new_leaks=%%d (baseline=%%d)\n%%s", %q, leakedCount-base, base, extractLeakedGoroutines(dump))
	}
}

func extractLeakedGoroutines(dump string) string {
	var out []string
	for _, block := range strings.Split(dump, "\n\n") {
		if strings.Contains(block, "(leaked)]") {
			lines := strings.Split(strings.TrimSpace(block), "\n")
			if len(lines) > 6 {
				lines = lines[:6]
			}
			out = append(out, strings.Join(lines, "\n"))
		}
	}
	return strings.Join(out, "\n---\n")
}
`

func RunOverlayProbe(
	repoRoot, absTargetFile string,
	origSrc []byte,
	targetLine int,
	pkgImportPath, pkgName string,
	reachingTests []string,
) (*ProbeResult, error) {
	tmpDir, err := os.MkdirTemp("", "gotia-probe-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmpDir)

	instrumentedSrc, err := instrumentTargetLine(absTargetFile, origSrc, targetLine)
	if err != nil {
		return nil, err
	}

	probeSrcPath := filepath.Join(tmpDir, "probed_target.go")
	if err := os.WriteFile(probeSrcPath, instrumentedSrc, 0o644); err != nil {
		return nil, err
	}

	companionRealPath := filepath.Join(tmpDir, "probe_companion.go")
	if err := os.WriteFile(companionRealPath, GenerateCompanionProbeFile(pkgName), 0o644); err != nil {
		return nil, err
	}

	sentinelRealPath := filepath.Join(tmpDir, "sentinel_test.go")
	sentinelCode := fmt.Sprintf(sentinelTemplate, pkgName, testjson.LeakMarkerPrefix)
	if err := os.WriteFile(sentinelRealPath, []byte(sentinelCode), 0o644); err != nil {
		return nil, err
	}

	pkgDir := filepath.Dir(absTargetFile)
	virtualCompanionPath := filepath.Join(pkgDir, "zz_gotia_probe_runtime.go")
	virtualSentinelPath := filepath.Join(pkgDir, "zz_gotia_overlay_sentinel_test.go")

	ovPath := filepath.Join(tmpDir, "overlay.json")
	ovBytes, err := json.Marshal(overlayJSON{
		Replace: map[string]string{
			absTargetFile:        probeSrcPath,
			virtualCompanionPath: companionRealPath,
			virtualSentinelPath:  sentinelRealPath,
		},
	})
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(ovPath, ovBytes, 0o644); err != nil {
		return nil, err
	}

	probeOutFile := filepath.Join(tmpDir, "probe_counts.json")
	baseLeakFile := filepath.Join(tmpDir, "baseline_leaks.txt")
	runRegex := buildOverlayRunRegex(reachingTests)

	start := time.Now()
	cmd := exec.Command("go", "test",
		"-json",
		"-vet=off",
		"-count=1",
		"-overlay="+ovPath,
		"-run="+runRegex,
		pkgImportPath,
	)
	cmd.Dir = repoRoot
	cmd.Env = append(os.Environ(),
		"GOTIA_PROBE_OUT="+probeOutFile,
		"GOTIA_RECORD_BASELINE_LEAKS="+baseLeakFile,
	)
	out, _ := cmd.CombinedOutput()
	elapsed := time.Since(start)

	sum, err := testjson.ParseBytes(out)
	if err != nil {
		return nil, fmt.Errorf("parse go test -json probe output: %w", err)
	}
	if len(sum.FailedPackages) > 0 {
		return nil, fmt.Errorf("probe build/package failed: %v", sum.FailedPackages)
	}

	obs := map[string]int{}
	if b, err := os.ReadFile(probeOutFile); err == nil {
		_ = json.Unmarshal(b, &obs)
	}
	baseLeaks := 0
	if b, err := os.ReadFile(baseLeakFile); err == nil {
		baseLeaks, _ = strconv.Atoi(strings.TrimSpace(string(b)))
	}

	return &ProbeResult{
		Observations:  obs,
		BaselineLeaks: baseLeaks,
		Elapsed:       elapsed,
	}, nil
}

func RunOverlayMutant(
	repoRoot, absTargetFile string,
	mutant MutantSpec,
	pkgImportPath, pkgName string,
	reachingTests []string,
	baselineLeaks int,
	probeElapsed time.Duration,
) model.MutationOutcome {
	tmpDir, err := os.MkdirTemp("", "gotia-mutant-*")
	if err != nil {
		return model.MutationOutcome{Description: mutant.Desc, Status: "INTERNAL_ERROR"}
	}
	defer os.RemoveAll(tmpDir)

	mutFile := filepath.Join(tmpDir, "mutated_target.go")
	_ = os.WriteFile(mutFile, mutant.MutatedSrc, 0o644)

	sentinelRealPath := filepath.Join(tmpDir, "sentinel_test.go")
	sentinelCode := fmt.Sprintf(sentinelTemplate, pkgName, testjson.LeakMarkerPrefix)
	_ = os.WriteFile(sentinelRealPath, []byte(sentinelCode), 0o644)

	pkgDir := filepath.Dir(absTargetFile)
	virtualSentinelPath := filepath.Join(pkgDir, "zz_gotia_overlay_sentinel_test.go")

	ovPath := filepath.Join(tmpDir, "overlay.json")
	ovBytes, _ := json.Marshal(overlayJSON{
		Replace: map[string]string{
			absTargetFile:       mutFile,
			virtualSentinelPath: sentinelRealPath,
		},
	})
	_ = os.WriteFile(ovPath, ovBytes, 0o644)

	timeout := max(5*time.Second, probeElapsed*4)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	runRegex := buildOverlayRunRegex(reachingTests)
	cmd := exec.CommandContext(ctx, "go", "test",
		"-json",
		"-vet=off",
		"-count=1",
		fmt.Sprintf("-timeout=%s", timeout),
		"-overlay="+ovPath,
		"-run="+runRegex,
		pkgImportPath,
	)
	cmd.Dir = repoRoot
	cmd.Env = append(os.Environ(), fmt.Sprintf("GOTIA_BASELINE_LEAKS=%d", baselineLeaks))

	out, _ := cmd.CombinedOutput()
	if ctx.Err() == context.DeadlineExceeded {
		return model.MutationOutcome{
			Description: mutant.Desc,
			Killed:      true,
			KilledBy:    []string{"timeout (" + timeout.String() + ")"},
			Status:      "KILLED_BY_TIMEOUT",
		}
	}

	sum, _ := testjson.ParseBytes(out)
	for _, fb := range sum.FailedPackages {
		if fb != "" && fb != "package_level_fail_or_panic" {
			return model.MutationOutcome{
				Description: mutant.Desc,
				Killed:      false,
				Status:      "BUILD_ERROR",
			}
		}
	}

	sentinelKey := pkgImportPath + "::" + sentinelTestName
	if leakSite, leaked := sum.FailedTests[sentinelKey]; leaked {
		delete(sum.FailedTests, sentinelKey)
		if len(sum.FailedTests) == 0 {
			msg := "goroutineleak"
			if len(leakSite.Messages) > 0 {
				msg = firstLine(leakSite.Messages[0])
			}
			return model.MutationOutcome{
				Description: mutant.Desc,
				Killed:      true,
				KilledBy:    []string{msg},
				Status:      "KILLED_BY_GOROUTINE_LEAK",
			}
		}
	}

	if len(sum.FailedTests) > 0 {
		var killers []string
		for _, site := range sum.FailedTests {
			if site.Location != "" {
				killers = append(killers, fmt.Sprintf("%s (%s)", site.Test, site.Location))
			} else {
				killers = append(killers, site.Test)
			}
		}
		return model.MutationOutcome{
			Description: mutant.Desc,
			Killed:      true,
			KilledBy:    killers,
			Status:      "KILLED_BY_ASSERTION",
		}
	}

	return model.MutationOutcome{
		Description: mutant.Desc,
		Killed:      false,
		Status:      "SURVIVED",
	}
}

func buildOverlayRunRegex(reachingTests []string) string {
	patterns := make([]string, 0, len(reachingTests)+1)
	for _, t := range reachingTests {
		if strings.HasPrefix(t, "^") {
			patterns = append(patterns, t)
		} else {
			patterns = append(patterns, "^"+t+"$")
		}
	}
	patterns = append(patterns, "^"+sentinelTestName+"$")
	return strings.Join(patterns, "|")
}

func instrumentTargetLine(filename string, src []byte, targetLine int) ([]byte, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, filename, src, parser.ParseComments)
	if err != nil {
		return nil, err
	}

	instrumented := false
	ast.Inspect(f, func(n ast.Node) bool {
		ifStmt, ok := n.(*ast.IfStmt)
		if !ok || instrumented {
			return true
		}
		if fset.Position(ifStmt.Cond.Pos()).Line != targetLine {
			return true
		}
		if bin, isBin := ifStmt.Cond.(*ast.BinaryExpr); isBin {
			switch bin.Op {
			case token.LAND:
				ifStmt.Cond = makeShortCircuitCall("__gotiaSCAnd", bin.X, bin.Y)
				instrumented = true
			case token.LOR:
				ifStmt.Cond = makeShortCircuitCall("__gotiaSCOr", bin.X, bin.Y)
				instrumented = true
			case token.LEQ, token.LSS, token.GEQ, token.GTR, token.EQL, token.NEQ:
				ifStmt.Cond = &ast.CallExpr{
					Fun: ast.NewIdent("__gotiaRelCmp"),
					Args: []ast.Expr{
						bin.X,
						bin.Y,
						&ast.BasicLit{Kind: token.STRING, Value: strconv.Quote(bin.Op.String())},
					},
				}
				instrumented = true
			}
		}
		if !instrumented {
			ifStmt.Cond = &ast.CallExpr{
				Fun:  ast.NewIdent("__gotiaBool"),
				Args: []ast.Expr{ifStmt.Cond},
			}
			instrumented = true
		}
		return false
	})

	if !instrumented {
		return nil, fmt.Errorf("no instrumentable `if` condition at line %d", targetLine)
	}

	var buf bytes.Buffer
	if err := format.Node(&buf, fset, f); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func makeShortCircuitCall(helper string, lhs, rhs ast.Expr) *ast.CallExpr {
	wrapBoolClosure := func(e ast.Expr) *ast.FuncLit {
		return &ast.FuncLit{
			Type: &ast.FuncType{
				Results: &ast.FieldList{List: []*ast.Field{{Type: ast.NewIdent("bool")}}},
			},
			Body: &ast.BlockStmt{List: []ast.Stmt{&ast.ReturnStmt{Results: []ast.Expr{e}}}},
		}
	}
	return &ast.CallExpr{
		Fun:  ast.NewIdent(helper),
		Args: []ast.Expr{wrapBoolClosure(lhs), wrapBoolClosure(rhs)},
	}
}

func firstLine(s string) string {
	if before, _, ok := strings.Cut(s, "\n"); ok {
		return before
	}
	return s
}
