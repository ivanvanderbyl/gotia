//go:build go1.27

package selector

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"go/token"
	"go/types"
	"os"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/ivanvanderbyl/gotia/internal/depgraph"
	"github.com/ivanvanderbyl/gotia/internal/model"
	"github.com/ivanvanderbyl/gotia/internal/normast"
	"golang.org/x/tools/go/packages"
	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"
)

const cacheSchemaVersion = "gotia-facts-go127-v1"

func (pl *Planner) loadWorkspaceFacts(workDir string, rm depgraph.ReachMap) (map[string]*normast.PackageFacts, error) {
	cfg := &packages.Config{
		Dir: workDir,
		Mode: packages.NeedName |
			packages.NeedFiles |
			packages.NeedCompiledGoFiles |
			packages.NeedImports |
			packages.NeedTypes |
			packages.NeedTypesInfo |
			packages.NeedSyntax |
			packages.NeedForTest,
		Tests:      true,
		BuildFlags: pl.BuildFlags,
		Fset:       token.NewFileSet(),
	}
	loaded, err := packages.Load(cfg, "./...")
	if err != nil {
		return nil, fmt.Errorf("packages.Load(%s): %w", workDir, err)
	}

	out := make(map[string]*normast.PackageFacts, len(loaded))
	for _, lp := range loaded {
		if lp.Types == nil || len(lp.Syntax) == 0 {
			continue
		}
		vid := lp.PkgPath
		if lp.ForTest != "" {
			vid = fmt.Sprintf("%s [%s.test]", lp.PkgPath, lp.ForTest)
		}

		srcKey := computeVariantInputDigest(lp, pl.BuildFlags)
		var cached normast.PackageFacts
		if pl.Cache != nil {
			if hit, err := pl.Cache.Get(srcKey, &cached); err == nil && hit {
				out[vid] = &cached
				continue
			}
		}

		pkgDir := ""
		if entry := rm[vid]; entry != nil && entry.Pkg != nil {
			pkgDir = entry.Pkg.Dir
		}
		facts := normast.Extract(pkgDir, lp.Types, lp.Syntax, cfg.Fset, lp.TypesInfo)
		facts.ForTest = lp.ForTest
		for _, e := range lp.Errors {
			facts.UncertainReasons = append(facts.UncertainReasons, "typecheck: "+e.Msg)
		}
		if pl.Cache != nil {
			_ = pl.Cache.Put(srcKey, facts)
		}
		out[vid] = facts
	}
	return out, nil
}

func computeVariantInputDigest(lp *packages.Package, buildFlags []string) [32]byte {
	h := sha256.New()
	fmt.Fprintf(h, "%s|%s|%s|%s|%v|%s|%s\n",
		cacheSchemaVersion, runtime.Version(), runtime.GOOS, runtime.GOARCH, buildFlags, lp.PkgPath, lp.ForTest)

	files := slices.Clone(lp.CompiledGoFiles)
	slices.Sort(files)
	for _, f := range files {
		fmt.Fprintf(h, "file:%s=%s\n", f, hashFileBytes(f))
	}
	depPaths := make([]string, 0, len(lp.Imports))
	for k := range lp.Imports {
		depPaths = append(depPaths, k)
	}
	slices.Sort(depPaths)
	for _, dp := range depPaths {
		if imp := lp.Imports[dp]; imp != nil && imp.Types != nil {
			scope := imp.Types.Scope()
			for _, name := range scope.Names() {
				if obj := scope.Lookup(name); obj.Exported() {
					fmt.Fprintf(h, "dep:%s.%s=%s\n", dp, name, types.TypeString(types.Unalias(obj.Type()), nil))
				}
			}
		}
	}
	var sum [32]byte
	copy(sum[:], h.Sum(nil))
	return sum
}

func hashFileBytes(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return "missing"
	}
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:16])
}

func diffFacts(base, head map[string]*normast.PackageFacts) map[string]*ChangedPackageDiff {
	diffs := make(map[string]*ChangedPackageDiff)
	allKeys := make(map[string]bool)
	for k := range base {
		allKeys[k] = true
	}
	for k := range head {
		allKeys[k] = true
	}

	for vid := range allKeys {
		bf, bok := base[vid]
		hf, hok := head[vid]
		if !bok || !hok {
			diffs[vid] = &ChangedPackageDiff{
				WholePackageReason: model.FallbackDeletedOrNonGoFile,
				DirtySymbols:       make(map[string]bool),
				DirtySuites:        make(map[string]bool),
			}
			continue
		}

		d := &ChangedPackageDiff{
			DirtySymbols: make(map[string]bool),
			DirtySuites:  make(map[string]bool),
		}
		if bf.DirectiveAndEmbedSum != hf.DirectiveAndEmbedSum {
			d.WholePackageReason = model.FallbackBuildOrEmbedChanged
		} else if bf.InitAndGlobalSum != hf.InitAndGlobalSum {
			d.WholePackageReason = model.FallbackInitOrGlobalChanged
		}

		syms := make(map[string]bool)
		for s := range bf.FuncBodyHashes {
			syms[s] = true
		}
		for s := range hf.FuncBodyHashes {
			syms[s] = true
		}
		for sym := range syms {
			if bf.FuncSigHashes[sym] != hf.FuncSigHashes[sym] || bf.FuncBodyHashes[sym] != hf.FuncBodyHashes[sym] {
				d.DirtySymbols[sym] = true
			}
		}

		bSuites := make(map[string]normast.SuiteFact, len(bf.Suites))
		for _, s := range bf.Suites {
			bSuites[s.RunnerFunc] = s
		}
		for _, hs := range hf.Suites {
			bs, ok := bSuites[hs.RunnerFunc]
			if !ok || bs.LifecycleHash != hs.LifecycleHash {
				d.DirtySuites[vid+"::"+hs.RunnerFunc] = true
				continue
			}
			for m, mh := range hs.MethodHashes {
				if bs.MethodHashes[m] != mh {
					d.DirtySymbols[fmt.Sprintf("%s::(%s).%s", hf.PkgPath, hs.SuiteType, m)] = true
				}
			}
		}

		if d.WholePackageReason != model.FallbackNone || len(d.DirtySymbols) > 0 || len(d.DirtySuites) > 0 {
			diffs[vid] = d
		}
	}
	return diffs
}

func buildExecutions(decisions []model.CandidateDecision) []model.PackageExecution {
	whole := make(map[string]model.FallbackReason)
	byPkg := make(map[string][]string)

	for _, d := range decisions {
		switch d.Decision {
		case model.RunPackage:
			whole[d.Package] = d.Fallback
		case model.RunTest, model.RunSuiteAll, model.RunSuiteMethod:
			byPkg[d.Package] = append(byPkg[d.Package], d.RunPattern)
		}
	}

	pkgs := make(map[string]bool)
	for p := range whole {
		pkgs[p] = true
	}
	for p := range byPkg {
		pkgs[p] = true
	}

	var execs []model.PackageExecution
	for _, pkg := range sortedKeys(pkgs) {
		if reason, isWhole := whole[pkg]; isWhole {
			execs = append(execs, model.PackageExecution{
				Package:    pkg,
				WholePkg:   true,
				GoTestArgs: []string{pkg},
				Reason:     string(reason),
			})
			continue
		}
		pats := slices.Clone(byPkg[pkg])
		slices.Sort(pats)
		pats = slices.Compact(pats)
		rx := joinRunPatterns(pats)
		execs = append(execs, model.PackageExecution{
			Package:    pkg,
			WholePkg:   false,
			RunRegex:   rx,
			GoTestArgs: []string{"-run", rx, pkg},
			Reason:     "targeted test selection",
		})
	}
	return execs
}

var plainTestRe = regexp.MustCompile(`^\^([A-Za-z0-9_]+)\$$`)

func joinRunPatterns(pats []string) string {
	if len(pats) == 1 {
		return pats[0]
	}
	var plain, complexPats []string
	for _, p := range pats {
		if m := plainTestRe.FindStringSubmatch(p); len(m) == 2 {
			plain = append(plain, m[1])
		} else {
			complexPats = append(complexPats, p)
		}
	}
	var groups []string
	if len(plain) > 0 {
		groups = append(groups, fmt.Sprintf("^(%s)$", strings.Join(plain, "|")))
	}
	groups = append(groups, complexPats...)
	return strings.Join(groups, "|")
}

func findMethodSSA(sp *ssa.Package, typeName, methodName string) *ssa.Function {
	obj := sp.Pkg.Scope().Lookup(typeName)
	if obj != nil {
		for _, typ := range []types.Type{obj.Type(), types.NewPointer(obj.Type())} {
			mset := sp.Prog.MethodSets.MethodSet(typ)
			if sel := mset.Lookup(sp.Pkg, methodName); sel != nil {
				if fn := sp.Prog.MethodValue(sel); fn != nil {
					return fn
				}
			}
		}
	}
	for fn := range ssautil.AllFunctions(sp.Prog) {
		if fn.Pkg == sp && fn.Name() == methodName && strings.Contains(fn.String(), typeName) {
			return fn
		}
	}
	return nil
}

func collectTestBearingPackages(rm depgraph.ReachMap) map[string]bool {
	out := make(map[string]bool)
	for _, entry := range rm {
		if entry.Pkg == nil || entry.Pkg.ForTest == "" {
			continue
		}
		base := entry.Pkg.ForTest
		if baseEntry := rm[base]; baseEntry != nil && baseEntry.Pkg != nil && baseEntry.Pkg.Module != nil && baseEntry.Pkg.Module.Main {
			out[base] = true
		}
	}
	return out
}

func testVariantIDs(rm depgraph.ReachMap, pkgPath string) []string {
	var ids []string
	for id, entry := range rm {
		if entry.Pkg != nil && entry.Pkg.ForTest == pkgPath {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

func sortedKeys(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func countSelectedTests(ds []model.CandidateDecision) int {
	n := 0
	for _, d := range ds {
		switch d.Decision {
		case model.RunTest, model.RunSuiteAll, model.RunSuiteMethod:
			n++
		}
	}
	return n
}

func countFallbacks(ds []model.CandidateDecision) int {
	n := 0
	for _, d := range ds {
		if d.Decision == model.RunPackage {
			n++
		}
	}
	return n
}
