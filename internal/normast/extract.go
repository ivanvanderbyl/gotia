//go:build go1.27

package normast

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"go/ast"
	"go/printer"
	"go/token"
	"go/types"
	"hash/maphash"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/tools/go/types/objectpath"
)

type SuiteFact struct {
	RunnerFunc    string            `json:"runner_func"`
	SuiteType     string            `json:"suite_type"`
	LifecycleHash string            `json:"lifecycle_hash"`
	MethodHashes  map[string]string `json:"method_hashes"`
}

type PackageFacts struct {
	PkgPath              string              `json:"pkg_path"`
	ForTest              string              `json:"for_test,omitzero"`
	ExportSurfaceSum     string              `json:"export_surface_sum"`
	DirectiveAndEmbedSum string              `json:"directive_embed_sum"`
	InitAndGlobalSum     string              `json:"init_global_sum"`
	FuncSigHashes        map[string]string   `json:"func_sig_hashes"`
	FuncBodyHashes       map[string]string   `json:"func_body_hashes"`
	OutboundRefs         map[string][]string `json:"outbound_refs"`
	AddressTaken         map[string]bool     `json:"address_taken"`
	TestFuncs            []string            `json:"test_funcs"`
	Suites               []SuiteFact         `json:"suites,omitzero"`
	UncertainReasons     []string            `json:"uncertain_reasons,omitzero"`
}

// TypeSurfaceDigest uses Go 1.27's types.Hasher and types.HasherIgnoreTags
// to distinguish structural API edits from struct-tag-only (`json:`, `db:`) tweaks.
type TypeSurfaceDigest struct {
	FullHash       uint64
	IgnoreTagsHash uint64
}

func HashLiveExportTypes(seed maphash.Seed, scope *types.Scope) map[string]TypeSurfaceDigest {
	var fullHasher types.Hasher
	var noTagHasher types.HasherIgnoreTags
	out := make(map[string]TypeSurfaceDigest)

	for _, name := range scope.Names() {
		obj := scope.Lookup(name)
		if !obj.Exported() {
			continue
		}
		t := types.Unalias(obj.Type())

		var hFull, hNoTag maphash.Hash
		hFull.SetSeed(seed)
		hNoTag.SetSeed(seed)
		fullHasher.Hash(&hFull, t)
		noTagHasher.Hash(&hNoTag, t)

		out[name] = TypeSurfaceDigest{
			FullHash:       hFull.Sum64(),
			IgnoreTagsHash: hNoTag.Sum64(),
		}
	}
	return out
}

var zeroFset = token.NewFileSet()

func Extract(pkgDir string, pkg *types.Package, files []*ast.File, fset *token.FileSet, info *types.Info) *PackageFacts {
	pf := &PackageFacts{
		PkgPath:        pkg.Path(),
		FuncSigHashes:  make(map[string]string),
		FuncBodyHashes: make(map[string]string),
		OutboundRefs:   make(map[string][]string),
		AddressTaken:   make(map[string]bool),
	}
	enc := new(objectpath.Encoder)

	sorted := slices.Clone(files)
	slices.SortFunc(sorted, func(a, b *ast.File) int {
		return strings.Compare(fset.Position(a.Pos()).Filename, fset.Position(b.Pos()).Filename)
	})

	var directives, embeds, initsAndGlobals []string
	suiteRunners := map[string]string{}
	suiteMethods := map[string]map[string]string{}
	suiteLifecycle := map[string][]string{}

	for _, f := range sorted {
		for _, cg := range f.Comments {
			for _, c := range cg.List {
				txt := strings.TrimSpace(c.Text)
				if isSignificantDirective(txt) {
					directives = append(directives, txt)
					if strings.HasPrefix(txt, "//go:linkname") {
						pf.UncertainReasons = append(pf.UncertainReasons, "go:linkname directive")
					}
					if pat, ok := strings.CutPrefix(txt, "//go:embed "); ok && pkgDir != "" {
						embeds = append(embeds, hashEmbedPatterns(pkgDir, strings.Fields(pat))...)
					}
				}
			}
		}

		for _, imp := range f.Imports {
			switch p := strings.Trim(imp.Path.Value, `"`); p {
			case "C", "plugin", "unsafe":
				pf.UncertainReasons = append(pf.UncertainReasons, "imports "+p)
			}
		}

		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.GenDecl:
				if d.Tok == token.VAR || d.Tok == token.CONST || d.Tok == token.TYPE {
					h := normalizedNodeHash(d, info)
					initsAndGlobals = append(initsAndGlobals, d.Tok.String()+":"+h)
					if d.Tok == token.TYPE {
						for _, spec := range d.Specs {
							ts := spec.(*ast.TypeSpec)
							suiteLifecycle[ts.Name.Name] = append(suiteLifecycle[ts.Name.Name], "struct:"+h)
						}
					}
				}
			case *ast.FuncDecl:
				sym := funcKey(d, enc, info)
				pf.FuncSigHashes[sym] = normalizedSignatureHash(d, info)
				bodyHash := normalizedNodeHash(d.Body, info)
				if d.Name.Name == "init" && d.Recv == nil {
					initsAndGlobals = append(initsAndGlobals, "init:"+bodyHash)
					continue
				}
				pf.FuncBodyHashes[sym] = bodyHash
				collectRefsAndUncertainty(pf, enc, sym, d.Body, info)

				if d.Recv == nil && isTopLevelRunnableTest(d.Name.Name, d.Type) {
					if suiteStruct := detectTestifySuiteRun(d.Body, info); suiteStruct != "" {
						suiteRunners[suiteStruct] = d.Name.Name
					} else {
						pf.TestFuncs = append(pf.TestFuncs, d.Name.Name)
					}
				}
				if recvType := receiverNamedType(d.Recv, info); recvType != "" {
					if isSuiteLifecycleMethod(d.Name.Name) {
						suiteLifecycle[recvType] = append(suiteLifecycle[recvType], d.Name.Name+":"+bodyHash)
					} else if strings.HasPrefix(d.Name.Name, "Test") {
						if suiteMethods[recvType] == nil {
							suiteMethods[recvType] = make(map[string]string)
						}
						suiteMethods[recvType][d.Name.Name] = bodyHash
					}
				}
			}
		}
	}

	for stName, runner := range suiteRunners {
		lc := suiteLifecycle[stName]
		slices.Sort(lc)
		pf.Suites = append(pf.Suites, SuiteFact{
			RunnerFunc:    runner,
			SuiteType:     stName,
			LifecycleHash: sha256Strings(lc),
			MethodHashes:  suiteMethods[stName],
		})
	}
	slices.SortFunc(pf.Suites, func(a, b SuiteFact) int { return strings.Compare(a.RunnerFunc, b.RunnerFunc) })
	slices.Sort(pf.TestFuncs)
	slices.Sort(pf.UncertainReasons)
	pf.UncertainReasons = slices.Compact(pf.UncertainReasons)

	pf.DirectiveAndEmbedSum = sha256Strings(slices.Concat(directives, embeds))
	pf.InitAndGlobalSum = sha256Strings(initsAndGlobals)
	pf.ExportSurfaceSum = hashCanonicalExportScope(pkg.Scope())
	return pf
}

func collectRefsAndUncertainty(
	pf *PackageFacts,
	enc *objectpath.Encoder,
	callerSym string,
	body *ast.BlockStmt,
	info *types.Info,
) {
	if body == nil {
		return
	}
	directCallIdents := make(map[*ast.Ident]bool)
	refSet := make(map[string]bool)

	ast.Inspect(body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.CallExpr:
			fun := ast.Unparen(x.Fun)
			switch idx := fun.(type) {
			case *ast.IndexExpr:
				fun = idx.X
			case *ast.IndexListExpr:
				fun = idx.X
			}
			switch callee := fun.(type) {
			case *ast.Ident:
				directCallIdents[callee] = true
			case *ast.SelectorExpr:
				directCallIdents[callee.Sel] = true
				if obj := info.Uses[callee.Sel]; obj != nil && obj.Pkg() != nil && obj.Pkg().Path() == "reflect" {
					if strings.Contains(obj.Name(), "MethodByName") || obj.Name() == "Call" {
						pf.UncertainReasons = append(pf.UncertainReasons, "reflect dynamic call in "+callerSym)
					}
				}
			}
		case *ast.KeyValueExpr:
			// Go 1.27 selector-key struct composite literals: Outer{Embedded.Field: val}
			if sel, ok := x.Key.(*ast.SelectorExpr); ok {
				if selInfo, ok := info.Selections[sel]; ok && selInfo.Obj() != nil && selInfo.Obj().Pkg() != nil {
					refSet[objectKey(enc, selInfo.Obj())] = true
				}
			}
		}
		return true
	})

	ast.Inspect(body, func(n ast.Node) bool {
		id, ok := n.(*ast.Ident)
		if !ok {
			return true
		}
		obj := info.Uses[id]
		if obj == nil || obj.Pkg() == nil {
			return true
		}
		if fn, isFn := obj.(*types.Func); isFn {
			orig := fn.Origin()
			key := objectKey(enc, orig)
			refSet[key] = true
			if !directCallIdents[id] {
				pf.AddressTaken[key] = true
			}
		} else if obj.Parent() == obj.Pkg().Scope() {
			refSet[objectKey(enc, obj)] = true
		}
		return true
	})

	refs := make([]string, 0, len(refSet))
	for r := range refSet {
		refs = append(refs, r)
	}
	slices.Sort(refs)
	pf.OutboundRefs[callerSym] = refs
}

func objectKey(enc *objectpath.Encoder, obj types.Object) string {
	if p, err := enc.For(obj); err == nil {
		return obj.Pkg().Path() + "::" + string(p)
	}
	return obj.Pkg().Path() + "::" + obj.Name()
}

func normalizedSignatureHash(d *ast.FuncDecl, info *types.Info) string {
	stub := &ast.FuncDecl{
		Recv: d.Recv,
		Name: d.Name,
		Type: d.Type, // Preserves Go 1.27 method-level TypeParams
	}
	return normalizedNodeHash(stub, info)
}

func normalizedNodeHash(node ast.Node, info *types.Info) string {
	if node == nil {
		return "nil"
	}
	var buf bytes.Buffer
	cfg := printer.Config{Mode: printer.RawFormat}
	_ = cfg.Fprint(&buf, zeroFset, node)
	ast.Inspect(node, func(n ast.Node) bool {
		if expr, ok := n.(ast.Expr); ok && info != nil {
			if tv, ok := info.Types[expr]; ok && tv.Value != nil {
				fmt.Fprintf(&buf, "|const:%s", tv.Value.ExactString())
			}
		}
		return true
	})
	sum := sha256.Sum256(buf.Bytes())
	return hex.EncodeToString(sum[:16])
}

func isSignificantDirective(txt string) bool {
	for _, prefix := range []string{"//go:build", "// +build", "//go:embed", "//go:linkname", "//go:noinline", "//go:nosplit", "// #cgo"} {
		if strings.HasPrefix(txt, prefix) {
			return true
		}
	}
	return false
}

func hashEmbedPatterns(dir string, patterns []string) []string {
	var out []string
	for _, pat := range patterns {
		matches, _ := filepath.Glob(filepath.Join(dir, pat))
		for _, m := range matches {
			_ = filepath.WalkDir(m, func(p string, d fs.DirEntry, err error) error {
				if err == nil && !d.IsDir() {
					b, _ := os.ReadFile(p)
					s := sha256.Sum256(b)
					rel, _ := filepath.Rel(dir, p)
					out = append(out, rel+":"+hex.EncodeToString(s[:16]))
				}
				return nil
			})
		}
	}
	slices.Sort(out)
	return out
}

func isTopLevelRunnableTest(name string, ft *ast.FuncType) bool {
	if ft.Params == nil || len(ft.Params.List) == 0 {
		return strings.HasPrefix(name, "Example")
	}
	if len(ft.Params.List) == 1 {
		return strings.HasPrefix(name, "Test") || strings.HasPrefix(name, "Fuzz")
	}
	return false
}

func detectTestifySuiteRun(body *ast.BlockStmt, info *types.Info) string {
	var found string
	ast.Inspect(body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) != 2 {
			return true
		}
		if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Run" {
			if obj := info.Uses[sel.Sel]; obj != nil && obj.Pkg() != nil && strings.HasSuffix(obj.Pkg().Path(), "testify/suite") {
				if tv, ok := info.Types[call.Args[1]]; ok {
					t := types.Unalias(tv.Type)
					if ptr, ok := t.(*types.Pointer); ok {
						t = types.Unalias(ptr.Elem())
					}
					if named, ok := t.(*types.Named); ok {
						found = named.Obj().Name()
					}
				}
			}
		}
		return true
	})
	return found
}

func receiverNamedType(recv *ast.FieldList, info *types.Info) string {
	if recv == nil || len(recv.List) == 0 {
		return ""
	}
	tv, ok := info.Types[recv.List[0].Type]
	if !ok {
		return ""
	}
	t := types.Unalias(tv.Type)
	if ptr, ok := t.(*types.Pointer); ok {
		t = types.Unalias(ptr.Elem())
	}
	if named, ok := t.(*types.Named); ok {
		return named.Obj().Name()
	}
	return ""
}

func isSuiteLifecycleMethod(name string) bool {
	switch name {
	case "SetupSuite", "TearDownSuite", "SetupTest", "TearDownTest", "BeforeTest", "AfterTest", "SetupSubTest", "TearDownSubTest":
		return true
	default:
		return false
	}
}

func funcKey(d *ast.FuncDecl, enc *objectpath.Encoder, info *types.Info) string {
	if obj := info.Defs[d.Name]; obj != nil {
		if fn, ok := obj.(*types.Func); ok && fn.Origin() != nil {
			obj = fn.Origin()
		}
		if p, err := enc.For(obj); err == nil {
			return obj.Pkg().Path() + "::" + string(p)
		}
		if obj.Pkg() != nil {
			return obj.Pkg().Path() + "::" + obj.Name()
		}
	}
	return d.Name.Name
}

func hashCanonicalExportScope(scope *types.Scope) string {
	var items []string
	for _, name := range scope.Names() {
		obj := scope.Lookup(name)
		if obj.Exported() {
			items = append(items, obj.Name()+":"+types.TypeString(types.Unalias(obj.Type()), nil))
		}
	}
	slices.Sort(items)
	return sha256Strings(items)
}

func sha256Strings(items []string) string {
	h := sha256.New()
	for _, it := range items {
		h.Write([]byte(it))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}
