//go:build go1.27

package explain

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ivanvanderbyl/gotia/internal/model"
	"golang.org/x/tools/go/callgraph"
	"golang.org/x/tools/go/callgraph/vta"
	"golang.org/x/tools/go/packages"
	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"
)

type targetSite struct {
	fnDecl   *ast.FuncDecl
	condExpr ast.Expr
}

// AnalyzeTarget locates the enclosing function and condition at relFile:line,
// auto-discovers reaching tests in the package via VTA if explicitTests is empty,
// runs `-overlay` runtime probes + micro-mutants + Go 1.27 `goroutineleak` checks,
// and synthesizes an actionable ExplainReport.
func AnalyzeTarget(repoRoot, relFile string, line int, explicitTests []string) (*model.ExplainReport, error) {
	absFile := filepath.Join(repoRoot, relFile)
	src, err := os.ReadFile(absFile)
	if err != nil {
		return nil, err
	}
	fset := token.NewFileSet()
	fileAST, err := parser.ParseFile(fset, absFile, src, parser.ParseComments)
	if err != nil {
		return nil, err
	}

	pkgImportPath, discoveredTests, err := discoverPackageAndReachingTests(repoRoot, filepath.Dir(absFile), fileAST.Name.Name, locateEnclosingFuncName(fset, fileAST, line), explicitTests)
	if err != nil {
		return nil, err
	}

	site := locateTarget(fset, fileAST, line)
	if site == nil || site.fnDecl == nil || site.condExpr == nil {
		return &model.ExplainReport{
			File:    relFile,
			Line:    line,
			Package: pkgImportPath,
			Verdict: model.VerdictUnsupported,
			Finding: fmt.Sprintf("No instrumentable branch condition found at %s:%d.", relFile, line),
		}, nil
	}

	exprStr := renderExpr(fset, site.condExpr)
	inputs := backwardSliceInputs(site.fnDecl, site.condExpr)

	if len(discoveredTests) == 0 {
		return &model.ExplainReport{
			File:              relFile,
			Line:              line,
			Package:           pkgImportPath,
			Function:          site.fnDecl.Name.Name,
			TargetExpr:        exprStr,
			InfluencingInputs: inputs,
			Verdict:           model.VerdictUnreachableStatic,
			Finding:           fmt.Sprintf("%s is not statically reachable from any test in %s.", site.fnDecl.Name.Name, pkgImportPath),
		}, nil
	}

	probe, err := RunOverlayProbe(repoRoot, absFile, src, line, pkgImportPath, fileAST.Name.Name, discoveredTests)
	if err != nil {
		return &model.ExplainReport{
			File:     relFile,
			Line:     line,
			Package:  pkgImportPath,
			Function: site.fnDecl.Name.Name,
			Verdict:  model.VerdictUnsupported,
			Finding:  "Runtime probe unsupported for construct: " + err.Error(),
		}, nil
	}

	if probe.Observations["entered_line"] == 0 {
		return &model.ExplainReport{
			File:              relFile,
			Line:              line,
			Package:           pkgImportPath,
			Function:          site.fnDecl.Name.Name,
			TargetExpr:        exprStr,
			InfluencingInputs: inputs,
			ReachingTests:     discoveredTests,
			Observations:      probe.Observations,
			Verdict:           model.VerdictReachableUnobs,
			Finding: fmt.Sprintf(
				"%s is statically reachable from %v, but line %d (%s) was never executed at runtime (influenced by %v).",
				site.fnDecl.Name.Name, discoveredTests, line, exprStr, inputs,
			),
		}, nil
	}

	mutants := GenerateLineMutants(absFile, src, line)
	var outcomes []model.MutationOutcome
	for _, m := range mutants {
		out := RunOverlayMutant(repoRoot, absFile, m, pkgImportPath, fileAST.Name.Name, discoveredTests, probe.BaselineLeaks, probe.Elapsed)
		outcomes = append(outcomes, out)
	}

	verdict, finding := synthesizeFinding(site.fnDecl.Name.Name, exprStr, inputs, probe.Observations, outcomes)
	return &model.ExplainReport{
		File:              relFile,
		Line:              line,
		Package:           pkgImportPath,
		Function:          site.fnDecl.Name.Name,
		TargetExpr:        exprStr,
		InfluencingInputs: inputs,
		ReachingTests:     discoveredTests,
		Observations:      probe.Observations,
		Mutations:         outcomes,
		Verdict:           verdict,
		Finding:           finding,
	}, nil
}

func locateEnclosingFuncName(fset *token.FileSet, f *ast.File, line int) string {
	for _, decl := range f.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok {
			start := fset.Position(fn.Pos()).Line
			end := fset.Position(fn.End()).Line
			if line >= start && line <= end {
				return fn.Name.Name
			}
		}
	}
	return ""
}

func locateTarget(fset *token.FileSet, f *ast.File, line int) *targetSite {
	var site targetSite
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		if line < fset.Position(fn.Pos()).Line || line > fset.Position(fn.End()).Line {
			continue
		}
		site.fnDecl = fn
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if site.condExpr != nil {
				return false
			}
			if ifStmt, ok := n.(*ast.IfStmt); ok && fset.Position(ifStmt.Cond.Pos()).Line == line {
				site.condExpr = ifStmt.Cond
				return false
			}
			return true
		})
	}
	return &site
}

func discoverPackageAndReachingTests(repoRoot, pkgDir, pkgName, targetFnName string, explicit []string) (string, []string, error) {
	cfg := &packages.Config{
		Dir:   pkgDir,
		Mode:  packages.LoadAllSyntax,
		Tests: true,
		Fset:  token.NewFileSet(),
	}
	pkgs, err := packages.Load(cfg, ".")
	if err != nil {
		return "", nil, err
	}
	pkgImportPath := "."
	for _, p := range pkgs {
		base, _ := strings.CutSuffix(p.PkgPath, "_test")
		if base != "" {
			pkgImportPath = base
			break
		}
	}
	if len(explicit) > 0 || targetFnName == "" {
		return pkgImportPath, explicit, nil
	}

	prog, ssaPkgs := ssautil.AllPackages(pkgs, ssa.InstantiateGenerics)
	prog.Build()
	cg := vta.CallGraph(ssautil.AllFunctions(prog), nil)

	var reaching []string
	seen := make(map[string]bool)
	for _, sp := range ssaPkgs {
		if sp == nil || sp.Pkg == nil {
			continue
		}
		for name, mem := range sp.Members {
			fn, ok := mem.(*ssa.Function)
			if !ok || !strings.HasPrefix(name, "Test") {
				continue
			}
			if nodeReachesTarget(cg.Nodes[fn], targetFnName) && !seen[name] {
				seen[name] = true
				reaching = append(reaching, name)
			}
		}
	}
	slices.Sort(reaching)
	return pkgImportPath, reaching, nil
}

func nodeReachesTarget(start *callgraph.Node, targetName string) bool {
	if start == nil {
		return false
	}
	q := []*callgraph.Node{start}
	seen := map[*callgraph.Node]bool{start: true}
	for len(q) > 0 {
		cur := q[0]
		q = q[1:]
		for _, e := range cur.Out {
			if e.Callee == nil || e.Callee.Func == nil {
				continue
			}
			fn := e.Callee.Func
			if fn.Origin() != nil {
				fn = fn.Origin()
			}
			if fn.Name() == targetName {
				return true
			}
			if !seen[e.Callee] {
				seen[e.Callee] = true
				q = append(q, e.Callee)
			}
		}
	}
	return false
}

func backwardSliceInputs(fn *ast.FuncDecl, target ast.Expr) []string {
	tainted := collectIdents(target)
	changed := true
	for changed {
		changed = false
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			assign, ok := n.(*ast.AssignStmt)
			if !ok {
				return true
			}
			lhsHit := false
			for _, lhs := range assign.Lhs {
				for id := range collectIdents(lhs) {
					if tainted[id] {
						lhsHit = true
					}
				}
			}
			if lhsHit {
				for _, rhs := range assign.Rhs {
					for id := range collectIdents(rhs) {
						if !tainted[id] {
							tainted[id] = true
							changed = true
						}
					}
				}
			}
			return true
		})
	}

	var params []string
	if fn.Recv != nil {
		for _, f := range fn.Recv.List {
			for _, n := range f.Names {
				if tainted[n.Name] {
					params = append(params, "receiver:"+n.Name)
				}
			}
		}
	}
	if fn.Type.Params != nil {
		for _, f := range fn.Type.Params.List {
			for _, n := range f.Names {
				if tainted[n.Name] {
					params = append(params, "param:"+n.Name)
				}
			}
		}
	}
	slices.Sort(params)
	return params
}

func collectIdents(e ast.Node) map[string]bool {
	m := make(map[string]bool)
	if e == nil {
		return m
	}
	ast.Inspect(e, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok {
			m[id.Name] = true
		}
		return true
	})
	return m
}

func renderExpr(fset *token.FileSet, e ast.Expr) string {
	var buf bytes.Buffer
	_ = format.Node(&buf, fset, e)
	return buf.String()
}

func synthesizeFinding(fnName, expr string, inputs []string, obs map[string]int, muts []model.MutationOutcome) (model.ExplainVerdict, string) {
	var notes []string
	if obs["sc_rhs_skipped"] > 0 && obs["sc_rhs_eval"] == 0 {
		notes = append(notes, "short-circuited RHS operand never evaluated independently")
	}
	for _, m := range muts {
		if !m.Killed && m.Status == "SURVIVED" {
			sideSummary := fmt.Sprintf("true=%d, false=%d", obs["cond_true"], obs["cond_false"])
			if obs["rel_lt"]+obs["rel_eq"]+obs["rel_gt"] > 0 {
				sideSummary = fmt.Sprintf("< [%dx], == [%dx], > [%dx]", obs["rel_lt"], obs["rel_eq"], obs["rel_gt"])
			}
			action := "Assert the caller-visible return value or side effect when this branch flips."
			if strings.Contains(m.Description, "<= to <") || strings.Contains(m.Description, ">= to >") {
				action = "Add a test at equality and assert the caller-visible outcome (e.g., returned/displayed fee)."
			}
			return model.VerdictObservedWeak, fmt.Sprintf(
				"%s's tests exercised %s (%s; inputs %v), but %s still passed. %s",
				fnName, expr, sideSummary, inputs, m.Description, action,
			)
		}
	}
	if len(notes) > 0 {
		return model.VerdictObservedWeak, fmt.Sprintf(
			"%s's tests reached %s (inputs %v), but %s.", fnName, expr, inputs, strings.Join(notes, "; "),
		)
	}
	return model.VerdictVerifiedStrong, fmt.Sprintf(
		"%s's tests exercised %s across branches and killed all %d boundary/branch mutants.",
		fnName, expr, len(muts),
	)
}
