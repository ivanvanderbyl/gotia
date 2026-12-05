//go:build go1.27

package selector

import (
	"fmt"
	"go/token"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ivanvanderbyl/gotia/internal/depgraph"
	"github.com/ivanvanderbyl/gotia/internal/factcache"
	"github.com/ivanvanderbyl/gotia/internal/model"
	"github.com/ivanvanderbyl/gotia/internal/normast"
	"golang.org/x/tools/go/callgraph"
	"golang.org/x/tools/go/callgraph/vta"
	"golang.org/x/tools/go/packages"
	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"
	"golang.org/x/tools/go/types/objectpath"
)

type Planner struct {
	Cache      *factcache.Store
	BuildFlags []string
}

type ChangedPackageDiff struct {
	WholePackageReason model.FallbackReason
	DirtySymbols       map[string]bool
	DirtySuites        map[string]bool
}

func (pl *Planner) BuildPlan(baseDir, headDir, baseRev, headRev string) (*model.TestPlan, error) {
	start := time.Now()
	baseRM, headRM, err := pl.loadBothReachMaps(baseDir, headDir)
	if err != nil {
		return nil, err
	}

	upgradedMods, modAffectedTestPkgs := depgraph.DiffModuleUpgrades(baseRM, headRM)

	baseFacts, err := pl.loadWorkspaceFacts(baseDir, baseRM)
	if err != nil {
		return nil, err
	}
	headFacts, err := pl.loadWorkspaceFacts(headDir, headRM)
	if err != nil {
		return nil, err
	}

	diffs := diffFacts(baseFacts, headFacts)

	testBearingPkgs := collectTestBearingPackages(headRM)
	conePkgs := make(map[string]bool)
	wholePkgReasons := make(map[string]model.FallbackReason)
	wholePkgWitness := make(map[string][]string)

	for pkgPath, modDesc := range modAffectedTestPkgs {
		if testBearingPkgs[pkgPath] {
			conePkgs[pkgPath] = true
			wholePkgReasons[pkgPath] = model.FallbackExternalModUpgrade
			wholePkgWitness[pkgPath] = []string{"module upgrade: " + modDesc}
		}
	}

	for testPkg := range testBearingPkgs {
		for _, vid := range testVariantIDs(headRM, testPkg) {
			entry := headRM[vid]
			if entry == nil {
				continue
			}
			if len(entry.ProblemReasons) > 0 {
				conePkgs[testPkg] = true
				wholePkgReasons[testPkg] = model.FallbackScanIncomplete
				wholePkgWitness[testPkg] = entry.ProblemReasons
			}
			reaches := []string{testPkg}
			for dep := range entry.InternalReach {
				reaches = append(reaches, dep)
			}
			for _, dep := range reaches {
				if d, ok := diffs[dep]; ok {
					conePkgs[testPkg] = true
					if d.WholePackageReason != model.FallbackNone && wholePkgReasons[testPkg] == model.FallbackNone {
						wholePkgReasons[testPkg] = d.WholePackageReason
						wholePkgWitness[testPkg] = []string{fmt.Sprintf("%s: %s", dep, d.WholePackageReason)}
					}
				}
				if hf := headFacts[dep]; hf != nil && len(hf.UncertainReasons) > 0 && diffs[dep] != nil {
					conePkgs[testPkg] = true
					wholePkgReasons[testPkg] = model.FallbackDynamicUncertainty
					wholePkgWitness[testPkg] = hf.UncertainReasons
				}
			}
		}
		for _, vid := range testVariantIDs(headRM, testPkg) {
			if d, ok := diffs[vid]; ok {
				conePkgs[testPkg] = true
				if d.WholePackageReason != model.FallbackNone && wholePkgReasons[testPkg] == model.FallbackNone {
					wholePkgReasons[testPkg] = d.WholePackageReason
					wholePkgWitness[testPkg] = []string{fmt.Sprintf("%s: %s", vid, d.WholePackageReason)}
				}
			}
		}
	}

	var decisions []model.CandidateDecision
	for _, pkgPath := range sortedKeys(testBearingPkgs) {
		if !conePkgs[pkgPath] {
			decisions = append(decisions, model.CandidateDecision{
				Package:  pkgPath,
				Variant:  "package",
				Decision: model.SkipOutsideCone,
			})
			continue
		}
		if reason := wholePkgReasons[pkgPath]; reason != model.FallbackNone {
			decisions = append(decisions, model.CandidateDecision{
				Package:  pkgPath,
				Variant:  "package",
				Decision: model.RunPackage,
				Fallback: reason,
				Witness:  wholePkgWitness[pkgPath],
			})
		}
	}

	var fineCone []string
	for pkgPath := range conePkgs {
		if wholePkgReasons[pkgPath] == model.FallbackNone {
			fineCone = append(fineCone, pkgPath)
		}
	}
	slices.Sort(fineCone)

	if len(fineCone) > 0 {
		fineDecisions, err := resolveTestsWithScopedVTA(headDir, pl.BuildFlags, fineCone, headFacts, diffs)
		if err != nil {
			for _, p := range fineCone {
				decisions = append(decisions, model.CandidateDecision{
					Package:  p,
					Variant:  "package",
					Decision: model.RunPackage,
					Fallback: model.FallbackScanIncomplete,
					Witness:  []string{"VTA fallback: " + err.Error()},
				})
			}
		} else {
			decisions = append(decisions, fineDecisions...)
		}
	}

	execs := buildExecutions(decisions)
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)

	backend := "none"
	var hits, misses int
	if pl.Cache != nil {
		backend = pl.Cache.Backend
		hits = int(pl.Cache.Hits.Load())
		misses = int(pl.Cache.Misses.Load())
	}

	return &model.TestPlan{
		BaseRev:         baseRev,
		HeadRev:         headRev,
		UpgradedModules: upgradedMods,
		Executions:      execs,
		Decisions:       decisions,
		Stats: model.PlanStats{
			TotalPackages:         len(testBearingPkgs),
			ConePackages:          len(conePkgs),
			SelectedPackages:      len(execs),
			SelectedTests:         countSelectedTests(decisions),
			WholePackageFallbacks: countFallbacks(decisions),
			CacheHits:             hits,
			CacheMisses:           misses,
			CacheBackend:          backend,
			AnalysisMillis:        time.Since(start).Milliseconds(),
			PeakAllocBytes:        ms.TotalAlloc,
		},
	}, nil
}

func (pl *Planner) loadBothReachMaps(baseDir, headDir string) (baseRM, headRM depgraph.ReachMap, err error) {
	var wg sync.WaitGroup
	var baseErr, headErr error
	wg.Go(func() {
		baseRM, baseErr = depgraph.BuildReachMap(baseDir, pl.BuildFlags...)
	})
	wg.Go(func() {
		headRM, headErr = depgraph.BuildReachMap(headDir, pl.BuildFlags...)
	})
	wg.Wait()
	if baseErr != nil {
		return nil, nil, baseErr
	}
	return baseRM, headRM, headErr
}

func resolveTestsWithScopedVTA(
	headDir string,
	buildFlags []string,
	conePkgs []string,
	headFacts map[string]*normast.PackageFacts,
	diffs map[string]*ChangedPackageDiff,
) ([]model.CandidateDecision, error) {
	cfg := &packages.Config{
		Dir:        headDir,
		Mode:       packages.LoadAllSyntax,
		Tests:      true,
		BuildFlags: buildFlags,
		Fset:       token.NewFileSet(),
	}
	pkgs, err := packages.Load(cfg, conePkgs...)
	if err != nil {
		return nil, err
	}
	prog, ssaPkgs := ssautil.AllPackages(pkgs, ssa.InstantiateGenerics)
	prog.Build()

	allFns := ssautil.AllFunctions(prog)
	cg := vta.CallGraph(allFns, nil)

	enc := new(objectpath.Encoder)
	dirtySyms := make(map[string]bool)
	dirtySuites := make(map[string]bool)
	for _, d := range diffs {
		for sym := range d.DirtySymbols {
			dirtySyms[sym] = true
		}
		for sr := range d.DirtySuites {
			dirtySuites[sr] = true
		}
	}

	ssaFnKey := func(fn *ssa.Function) string {
		if fn.Object() != nil && fn.Object().Pkg() != nil {
			if p, err := enc.For(fn.Object()); err == nil {
				return fn.Object().Pkg().Path() + "::" + string(p)
			}
			return fn.Object().Pkg().Path() + "::" + fn.Object().Name()
		}
		if fn.Pkg != nil && fn.Pkg.Pkg != nil {
			return fn.Pkg.Pkg.Path() + "::" + fn.Name()
		}
		return fn.String()
	}

	var out []model.CandidateDecision
	seenCandidate := make(map[string]bool)

	for _, sp := range ssaPkgs {
		if sp == nil || sp.Pkg == nil {
			continue
		}
		pkgPath, isExt := strings.CutSuffix(sp.Pkg.Path(), "_test")
		variant := "internal_test"
		if isExt {
			variant = "external_test"
		}
		vid := fmt.Sprintf("%s [%s.test]", sp.Pkg.Path(), pkgPath)
		facts := headFacts[vid]
		if facts == nil {
			continue
		}

		for _, tfName := range facts.TestFuncs {
			candID := vid + "::" + tfName
			if seenCandidate[candID] {
				continue
			}
			seenCandidate[candID] = true

			ssaFn := sp.Func(tfName)
			witness := bfsWitnessToDirty(cg, ssaFn, dirtySyms, ssaFnKey)
			if len(witness) > 0 {
				out = append(out, model.CandidateDecision{
					Package:    pkgPath,
					Variant:    variant,
					TestFunc:   tfName,
					RunPattern: fmt.Sprintf("^%s$", tfName),
					Decision:   model.RunTest,
					Witness:    witness,
				})
			} else {
				out = append(out, model.CandidateDecision{
					Package:  pkgPath,
					Variant:  variant,
					TestFunc: tfName,
					Decision: model.SkipUnreachable,
				})
			}
		}

		for _, suite := range facts.Suites {
			if dirtySuites[vid+"::"+suite.RunnerFunc] {
				out = append(out, model.CandidateDecision{
					Package:    pkgPath,
					Variant:    variant,
					TestFunc:   suite.RunnerFunc,
					RunPattern: fmt.Sprintf("^%s$", suite.RunnerFunc),
					Decision:   model.RunSuiteAll,
					Fallback:   model.FallbackSuiteLifecycleChange,
					Witness:    []string{suite.SuiteType + " lifecycle/struct modified"},
				})
				continue
			}
			methodNames := make([]string, 0, len(suite.MethodHashes))
			for m := range suite.MethodHashes {
				methodNames = append(methodNames, m)
			}
			slices.Sort(methodNames)
			for _, mName := range methodNames {
				mFn := findMethodSSA(sp, suite.SuiteType, mName)
				witness := bfsWitnessToDirty(cg, mFn, dirtySyms, ssaFnKey)
				if len(witness) > 0 {
					out = append(out, model.CandidateDecision{
						Package:     pkgPath,
						Variant:     variant,
						TestFunc:    suite.RunnerFunc,
						SuiteMethod: mName,
						RunPattern:  fmt.Sprintf("^%s$/^%s$", suite.RunnerFunc, mName),
						Decision:    model.RunSuiteMethod,
						Witness:     witness,
					})
				} else {
					out = append(out, model.CandidateDecision{
						Package:     pkgPath,
						Variant:     variant,
						TestFunc:    suite.RunnerFunc,
						SuiteMethod: mName,
						Decision:    model.SkipUnreachable,
					})
				}
			}
		}
	}
	return out, nil
}

func matchesDirtySymbol(fn *ssa.Function, dirty map[string]bool, keyFn func(*ssa.Function) string) bool {
	target := fn
	if fn.Origin() != nil {
		target = fn.Origin()
	}
	ck := keyFn(target)
	if dirty[ck] {
		return true
	}
	if prefix, _, ok := strings.CutLast(ck, "$"); ok && dirty[prefix] {
		return true
	}
	return false
}

func bfsWitnessToDirty(cg *callgraph.Graph, root *ssa.Function, dirty map[string]bool, keyFn func(*ssa.Function) string) []string {
	if root == nil {
		return nil
	}
	if matchesDirtySymbol(root, dirty, keyFn) {
		return []string{keyFn(root) + " (directly modified)"}
	}
	startNode := cg.Nodes[root]
	if startNode == nil {
		return nil
	}
	type item struct {
		node *callgraph.Node
		path []string
	}
	q := []item{{node: startNode, path: []string{root.RelString(nil)}}}
	visited := map[*callgraph.Node]bool{startNode: true}

	for len(q) > 0 {
		cur := q[0]
		q = q[1:]

		var nextNodes []*callgraph.Node
		for _, edge := range cur.node.Out {
			if edge.Callee != nil {
				nextNodes = append(nextNodes, edge.Callee)
			}
		}
		for _, anon := range cur.node.Func.AnonFuncs {
			if an := cg.Nodes[anon]; an != nil {
				nextNodes = append(nextNodes, an)
			}
		}

		for _, callee := range nextNodes {
			if callee.Func == nil {
				continue
			}
			nextPath := append(slices.Clone(cur.path), callee.Func.RelString(nil))
			if matchesDirtySymbol(callee.Func, dirty, keyFn) {
				return nextPath
			}
			if !visited[callee] {
				visited[callee] = true
				q = append(q, item{node: callee, path: nextPath})
			}
		}
	}
	return nil
}

func RenderGoTestCLI(plan *model.TestPlan, coalesce bool) string {
	if len(plan.Executions) == 0 {
		return ""
	}
	if coalesce {
		var pkgs, patterns []string
		anyWhole := false
		for _, ex := range plan.Executions {
			pkgs = append(pkgs, ex.Package)
			if ex.WholePkg {
				anyWhole = true
			} else if ex.RunRegex != "" {
				patterns = append(patterns, ex.RunRegex)
			}
		}
		if anyWhole || len(patterns) == 0 {
			return strings.Join(pkgs, " ") + "\n"
		}
		return fmt.Sprintf("-run %s %s\n", strings.Join(patterns, "|"), strings.Join(pkgs, " "))
	}

	var lines, wholeBatch []string
	for _, ex := range plan.Executions {
		if ex.WholePkg {
			wholeBatch = append(wholeBatch, ex.Package)
		} else {
			lines = append(lines, strings.Join(ex.GoTestArgs, " "))
		}
	}
	if len(wholeBatch) > 0 {
		lines = slices.Concat([]string{strings.Join(wholeBatch, " ")}, lines)
	}
	return strings.Join(lines, "\n") + "\n"
}
