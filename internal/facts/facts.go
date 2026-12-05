//go:build go1.27

// Package facts extracts, from one type-checked package, everything the
// impact analysis needs to know about it: which declarations each
// declaration depends on, and which tests it defines.
//
// # The dependency relation
//
// A declaration D depends on X when running D's code can run X's code, or
// when D's meaning is derived from X's text. The analysis never tries to work
// out which values reach a call. It records four kinds of edge, each of which
// over-approximates one way that code gets run:
//
//   - A direct reference. D names a function, method, variable, constant or
//     type. This covers static calls, function values and method values.
//   - Interface dispatch. D calls or names an interface method. The call can
//     land on any concrete method with the same name and signature.
//   - Boxing. D converts a value of concrete type C to an interface type, or
//     instantiates generic code with C. After that the value can reach code
//     the analysis does not read (the standard library, other modules,
//     reflection), which can call any exported method of C and of every type
//     reachable from C's fields and method signatures.
//   - Initialisation. A package's init functions and variable initialisers
//     with side effects run in every binary that links the package.
//
// A method that runs was called statically, or through an interface, or by
// code outside the workspace, or by reflection. The last three need a boxed
// receiver, so one of the first three edges leads to it from code that ran
// earlier. By induction every function a test runs is reachable from the
// test, its TestMain, or the init code of a linked package.
package facts

import (
	"go/ast"
	"go/token"
	"go/types"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/ivanvanderbyl/gotia/internal/declhash"
	"github.com/ivanvanderbyl/gotia/internal/load"
)

// Version changes whenever extraction changes, so cached facts from an older
// analyser are never reused.
const Version = "facts-4"

// Node key prefixes.
const (
	// InitSuffix names the node for a package's initialisation code.
	InitSuffix = "#init"
	// TestInitSuffix names the node for initialisation code in _test.go files.
	TestInitSuffix = "#init~test"
	BoxPrefix      = "box:"
	DispatchPrefix = "~"
	// SourceNode stands for the text of every Go file in the workspace. A
	// declaration that reads Go source from disk refers to it, because
	// what it does can change with any edit to any file, including one
	// that changes no declaration.
	SourceNode = "source:go"
	// SuitePrefix names the node that stands for "the Test methods of this
	// testify suite type get run". The box of a suite type refers to it
	// instead of to the Test methods, so that a runner whose suite type is
	// known statically can be narrowed to single methods.
	SuitePrefix = "suite:"
)

// Package is the facts of one package variant.
type Package struct {
	// ID is the go list ID of the variant the facts were taken from.
	ID string
	// Path is the import path the declarations are keyed under.
	Path string
	// ForTest is the package whose test binary runs this variant's tests.
	ForTest string
	// Opaque lists reasons the package's calls cannot be read from source.
	Opaque []string
	// Strings holds the node keys that Refs index into.
	Strings []string
	Decls   []Decl
	// Boxes are the box nodes of the named types declared in the package.
	Boxes   []Box
	Methods []Method
	Tests   []Test
	// SuiteTypes are the testify suite types declared in the package, with
	// the keys of the Test methods declared on them.
	SuiteTypes []SuiteType
	// IfaceMethods are the names of the methods of the interface types
	// written in the package, sorted.
	IfaceMethods []string
	// InitEffects reports that linking the package runs code: it has an
	// init function, a variable initialiser with side effects, or code the
	// analyser cannot read.
	InitEffects bool
}

// SuiteType is a struct type that embeds testify's suite.Suite.
type SuiteType struct {
	Type    string
	Methods []string
}

// Decl is one package-level declaration.
type Decl struct {
	// Key is the name, "Type.Method", or "init" or "init~test".
	Key  string
	Kind byte
	File string
	Line int
	End  int
	// Test reports that the declaration is in a _test.go file.
	Test bool
	// Impure reports a variable whose initialiser has side effects.
	Impure bool
	// Embed reports a variable with a //go:embed directive.
	Embed bool
	Refs  []uint32
}

// Box is what becomes callable once a value of the type escapes.
type Box struct {
	Type string
	Refs []uint32
}

// Method is a concrete method, described for interface dispatch.
type Method struct {
	// Key is the declaration key, "Type.Method".
	Key  string
	Name string
	// Shape is the dispatch key of the method. See DispatchKey.
	Shape string
}

// Test is a function the go command runs.
type Test struct {
	Name string
	// Kind is 'T' for a test, 'F' for a fuzz test, 'E' for an example and
	// 'M' for TestMain.
	Kind byte
	// Suites are the testify suites the function runs with suite.Run.
	Suites []Suite
}

// Suite is a testify suite type and the methods suite.Run would call.
type Suite struct {
	Type    string
	Methods []SuiteMethod
}

// SuiteMethod is one Test method of a suite.
type SuiteMethod struct {
	Name string
	// Node is the key of the declaration, which may live in another package
	// when the method is promoted from an embedded type.
	Node string
}

// DeclNode returns the node key of a declaration.
func DeclNode(pkgPath, key string) string { return pkgPath + "#" + key }

// DispatchKey returns the node key shared by an interface method and the
// concrete methods it can dispatch to. sig is empty when the signature
// mentions a type parameter and so cannot be compared textually.
func DispatchKey(name string, params, results int, sig string) string {
	return DispatchPrefix + name + "/" + strconv.Itoa(params) + "/" + strconv.Itoa(results) + "|" + sig
}

// SplitDispatchKey splits a dispatch key into the part that must match
// exactly and the signature.
func SplitDispatchKey(key string) (shape, sig string) {
	i := strings.IndexByte(key, '|')
	return key[:i], key[i+1:]
}

type extractor struct {
	in      *load.Inspected
	indexed func(pkgPath string) bool
	out     *Package
	strIdx  map[string]uint32

	suiteTypes map[string]bool     // local type name -> embeds testify's suite.Suite
	exported   map[string][]string // local type name -> exported method keys
	methodSigs map[string][]*types.Signature
}

// Extract computes the facts of a package. indexed reports whether a package
// path belongs to the workspace, which decides whether references into it
// are recorded.
func Extract(in *load.Inspected, indexed func(pkgPath string) bool) *Package {
	x := &extractor{
		in:         in,
		indexed:    indexed,
		out:        &Package{ID: in.Meta.ID, Path: in.Types.Path(), ForTest: in.Meta.ForTest},
		strIdx:     map[string]uint32{},
		suiteTypes: map[string]bool{},
		exported:   map[string][]string{},
		methodSigs: map[string][]*types.Signature{},
	}
	if in.Meta.HasNonGoCode() {
		x.out.Opaque = append(x.out.Opaque, "links cgo, assembly or object files")
	}

	type typeDecl struct {
		name string
		obj  *types.TypeName
	}
	var typeDecls []typeDecl
	initRefs := map[bool]map[string]bool{false: {}, true: {}} // keyed by "in a test file"
	var all []string

	ifaceMethods := map[string]bool{}
	for _, file := range in.Files {
		ast.Inspect(file, func(n ast.Node) bool {
			if it, ok := n.(*ast.InterfaceType); ok && it.Methods != nil {
				for _, f := range it.Methods.List {
					for _, name := range f.Names {
						ifaceMethods[name.Name] = true
					}
				}
			}
			return true
		})
	}
	for name := range ifaceMethods {
		x.out.IfaceMethods = append(x.out.IfaceMethods, name)
	}
	slices.Sort(x.out.IfaceMethods)

	for _, file := range in.Files {
		pos := in.Fset.Position(file.Pos())
		fileName := filepath.Base(pos.Filename)
		test := load.IsTestFile(fileName)
		for _, cg := range file.Comments {
			for _, c := range cg.List {
				if strings.HasPrefix(c.Text, "//go:linkname") {
					x.out.Opaque = append(x.out.Opaque, "uses //go:linkname in "+fileName)
				}
			}
		}
		lines := func(n ast.Node) (int, int) {
			return in.Fset.Position(n.Pos()).Line, in.Fset.Position(n.End()).Line
		}

		for _, d := range file.Decls {
			switch d := d.(type) {
			case *ast.FuncDecl:
				if d.Name.Name == "_" {
					continue
				}
				refs := x.refsOf(d)
				line, end := lines(d)
				switch {
				case d.Recv == nil && d.Name.Name == "init":
					x.out.InitEffects = true
					for r := range refs {
						initRefs[test][r] = true
					}
				case d.Recv != nil && len(d.Recv.List) == 1:
					recv := declhash.ReceiverName(d.Recv.List[0].Type)
					key := recv + "." + d.Name.Name
					x.addDecl(Decl{Key: key, Kind: 'm', File: fileName, Line: line, End: end, Test: test}, refs)
					all = append(all, key)
					if fn, ok := in.Info.Defs[d.Name].(*types.Func); ok {
						sig := fn.Signature()
						x.out.Methods = append(x.out.Methods, Method{Key: key, Name: d.Name.Name, Shape: x.shape(d.Name.Name, sig, true)})
						if d.Name.IsExported() {
							x.exported[recv] = append(x.exported[recv], key)
							x.methodSigs[recv] = append(x.methodSigs[recv], sig)
						}
					}
				default:
					x.addDecl(Decl{Key: d.Name.Name, Kind: 'f', File: fileName, Line: line, End: end, Test: test}, refs)
					all = append(all, d.Name.Name)
					if test {
						x.addTest(d)
					}
				}
			case *ast.GenDecl:
				switch d.Tok {
				case token.TYPE:
					for _, spec := range d.Specs {
						ts := spec.(*ast.TypeSpec)
						if ts.Name.Name == "_" {
							continue
						}
						line, end := lines(ts)
						x.addDecl(Decl{Key: ts.Name.Name, Kind: 't', File: fileName, Line: line, End: end, Test: test}, x.refsOf(ts))
						all = append(all, ts.Name.Name)
						if tn, ok := in.Info.Defs[ts.Name].(*types.TypeName); ok && !tn.IsAlias() {
							typeDecls = append(typeDecls, typeDecl{ts.Name.Name, tn})
							x.suiteTypes[ts.Name.Name] = embedsSuite(tn.Type(), map[types.Type]bool{})
						}
					}
				case token.CONST:
					refs := x.refsOf(d)
					line, end := lines(d)
					for _, spec := range d.Specs {
						for _, n := range spec.(*ast.ValueSpec).Names {
							if n.Name != "_" {
								x.addDecl(Decl{Key: n.Name, Kind: 'c', File: fileName, Line: line, End: end, Test: test}, refs)
								all = append(all, n.Name)
							}
						}
					}
				case token.VAR:
					for _, spec := range d.Specs {
						vs := spec.(*ast.ValueSpec)
						impure := slices.ContainsFunc(vs.Values, x.hasEffects)
						embed := hasEmbedDirective(d.Doc) || hasEmbedDirective(vs.Doc)
						refs := x.refsOf(vs)
						line, end := lines(vs)
						if impure {
							x.out.InitEffects = true
							for r := range refs {
								initRefs[test][r] = true
							}
						}
						for _, n := range vs.Names {
							if n.Name == "_" {
								continue // a pure blank variable has no effect at run time
							}
							if impure {
								initRefs[test][DeclNode(x.out.Path, n.Name)] = true
							}
							x.addDecl(Decl{Key: n.Name, Kind: 'v', File: fileName, Line: line, End: end, Test: test, Impure: impure, Embed: embed}, refs)
							all = append(all, n.Name)
						}
					}
				}
			}
		}
	}

	for _, td := range typeDecls {
		x.addBox(td.name, td.obj)
	}

	// When calls cannot be read from the source, any declaration may run
	// during initialisation as far as the analysis can tell.
	if len(x.out.Opaque) > 0 {
		x.out.InitEffects = true
		for _, key := range all {
			initRefs[false][DeclNode(x.out.Path, key)] = true
		}
	}
	x.addDecl(Decl{Key: "init", Kind: 'i'}, initRefs[false])
	if len(initRefs[true]) > 0 {
		x.addDecl(Decl{Key: "init~test", Kind: 'i', Test: true}, initRefs[true])
	}

	slices.Sort(x.out.Opaque)
	x.out.Opaque = slices.Compact(x.out.Opaque)
	return x.out
}

func (x *extractor) intern(s string) uint32 {
	if i, ok := x.strIdx[s]; ok {
		return i
	}
	i := uint32(len(x.out.Strings))
	x.out.Strings = append(x.out.Strings, s)
	x.strIdx[s] = i
	return i
}

func (x *extractor) internAll(refs map[string]bool) []uint32 {
	out := make([]uint32, 0, len(refs))
	for r := range refs {
		out = append(out, x.intern(r))
	}
	slices.Sort(out)
	return out
}

func (x *extractor) addDecl(d Decl, refs map[string]bool) {
	delete(refs, DeclNode(x.out.Path, d.Key))
	d.Refs = x.internAll(refs)
	x.out.Decls = append(x.out.Decls, d)
}

// addBox records what a value of a named type exposes once it has been
// converted to an interface.
func (x *extractor) addBox(name string, tn *types.TypeName) {
	if types.IsInterface(tn.Type()) {
		return
	}
	refs := map[string]bool{}
	suite := x.suiteTypes[name]
	var suiteMethods []string
	for _, key := range x.exported[name] {
		// suite.Run calls Test methods through t.Run, so `go test -run`
		// decides which of them run. They are selected one by one.
		if suite && strings.HasPrefix(key[strings.IndexByte(key, '.')+1:], "Test") {
			suiteMethods = append(suiteMethods, key)
			continue
		}
		refs[DeclNode(x.out.Path, key)] = true
	}
	if suite {
		refs[SuitePrefix+DeclNode(x.out.Path, name)] = true
		slices.Sort(suiteMethods)
		x.out.SuiteTypes = append(x.out.SuiteTypes, SuiteType{Type: name, Methods: suiteMethods})
	}
	add := func(s string) { refs[s] = true }
	x.boxRefs(tn.Type().Underlying(), add, map[types.Type]bool{})
	for _, sig := range x.methodSigs[name] {
		x.boxRefs(sig.Params(), add, map[types.Type]bool{})
		x.boxRefs(sig.Results(), add, map[types.Type]bool{})
	}
	delete(refs, BoxPrefix+DeclNode(x.out.Path, name))
	x.out.Boxes = append(x.out.Boxes, Box{Type: name, Refs: x.internAll(refs)})
}

// boxRefs reports the box node of every workspace type that can be reached
// from a value of type t.
func (x *extractor) boxRefs(t types.Type, add func(string), seen map[types.Type]bool) {
	if t == nil || seen[t] {
		return
	}
	seen[t] = true
	switch t := types.Unalias(t).(type) {
	case *types.Named:
		for ta := range t.TypeArgs().Types() {
			x.boxRefs(ta, add, seen)
		}
		obj := t.Obj()
		if obj.Pkg() == nil || !x.indexed(obj.Pkg().Path()) {
			return
		}
		if obj.Parent() != obj.Pkg().Scope() {
			x.boxRefs(t.Underlying(), add, seen) // a type declared inside a function
			return
		}
		if !types.IsInterface(t) {
			add(BoxPrefix + DeclNode(obj.Pkg().Path(), obj.Name()))
		}
	case *types.Pointer:
		x.boxRefs(t.Elem(), add, seen)
	case *types.Slice:
		x.boxRefs(t.Elem(), add, seen)
	case *types.Array:
		x.boxRefs(t.Elem(), add, seen)
	case *types.Chan:
		x.boxRefs(t.Elem(), add, seen)
	case *types.Map:
		x.boxRefs(t.Key(), add, seen)
		x.boxRefs(t.Elem(), add, seen)
	case *types.Struct:
		for f := range t.Fields() {
			x.boxRefs(f.Type(), add, seen)
		}
	case *types.Signature:
		x.boxRefs(t.Params(), add, seen)
		x.boxRefs(t.Results(), add, seen)
	case *types.Tuple:
		for v := range t.Variables() {
			x.boxRefs(v.Type(), add, seen)
		}
	}
}

// objectNode returns the node key of a package-level object or concrete
// method of a workspace package, or "".
func (x *extractor) objectNode(obj types.Object) string {
	pkg := obj.Pkg()
	if pkg == nil || !x.indexed(pkg.Path()) {
		return ""
	}
	switch obj := obj.(type) {
	case *types.Func:
		obj = obj.Origin()
		recv := obj.Signature().Recv()
		if recv == nil {
			if obj.Name() == "init" || obj.Name() == "_" {
				return ""
			}
			return DeclNode(pkg.Path(), obj.Name())
		}
		if named := namedOf(recv.Type()); named != nil && !types.IsInterface(named) {
			if named.Obj().Parent() != pkg.Scope() {
				return ""
			}
			return DeclNode(pkg.Path(), named.Obj().Name()+"."+obj.Name())
		}
		return ""
	case *types.Var:
		if obj.IsField() || obj.Parent() != pkg.Scope() {
			return ""
		}
	case *types.Const, *types.TypeName:
		if obj.Parent() != pkg.Scope() {
			return ""
		}
	default:
		return ""
	}
	if obj.Name() == "_" {
		return ""
	}
	return DeclNode(pkg.Path(), obj.Name())
}

// refsOf collects the nodes a declaration depends on.
func (x *extractor) refsOf(root ast.Node) map[string]bool {
	info := x.in.Info
	refs := map[string]bool{}
	add := func(s string) {
		if s != "" {
			refs[s] = true
		}
	}
	box := func(t types.Type) { x.boxRefs(t, add, map[types.Type]bool{}) }
	// conv records a conversion of a value of type from to type to.
	conv := func(to, from types.Type) {
		if to == nil || from == nil || !isInterface(to) || isInterface(from) || isTypeParam(from) {
			return
		}
		box(from)
	}
	convExpr := func(to types.Type, e ast.Expr) { conv(to, info.TypeOf(e)) }
	// convList matches values against the types they are assigned to,
	// allowing for a single call that returns several values.
	convList := func(n int, target func(int) types.Type, values []ast.Expr) {
		switch {
		case len(values) == n:
			for i, v := range values {
				convExpr(target(i), v)
			}
		case len(values) == 1:
			if tuple, ok := info.TypeOf(values[0]).(*types.Tuple); ok {
				for i := 0; i < tuple.Len() && i < n; i++ {
					conv(target(i), tuple.At(i).Type())
				}
			}
		}
	}

	inTest := load.IsTestFile(x.in.Fset.Position(root.Pos()).Filename)
	var runsCommand, namesTool bool
	defer func() {
		// Running the go command or git reads the working tree.
		if runsCommand && namesTool {
			refs[SourceNode] = true
		}
	}()

	ast.PreorderStack(root, nil, func(n ast.Node, stack []ast.Node) bool {
		switch n := n.(type) {
		case *ast.Ident:
			if obj := info.Uses[n]; obj != nil {
				x.useObject(obj, add)
				if pkg := obj.Pkg(); pkg != nil {
					switch {
					case inspectsSource(pkg.Path()):
						add(SourceNode)
					case pkg.Path() == "os/exec" && (obj.Name() == "Command" || obj.Name() == "CommandContext"):
						runsCommand = true
					}
				}
			}
			if inst, ok := info.Instances[n]; ok && boxesTypeArgs(info.Uses[n]) {
				for ta := range inst.TypeArgs.Types() {
					box(ta)
				}
			}

		case *ast.BasicLit:
			if n.Kind != token.STRING {
				break
			}
			value, err := strconv.Unquote(n.Value)
			if err != nil {
				break
			}
			switch {
			case value == "go" || value == "gofmt" || value == "git":
				namesTool = true
			case inTest && namesGoFile(value):
				// A test that names a Go file is taken to read it. In
				// other code the name is far more often part of a log
				// line or a stack trace.
				add(SourceNode)
			}

		case *ast.SelectorExpr:
			if sel := info.Selections[n]; sel != nil {
				// Depend on the type the field or method was found
				// through: its layout and embedding decide what the
				// selector means.
				if named := namedOf(sel.Recv()); named != nil {
					add(x.objectNode(named.Obj()))
				}
			}

		case *ast.CallExpr:
			tv := info.Types[n.Fun]
			switch {
			case tv.IsType():
				if len(n.Args) == 1 {
					convExpr(tv.Type, n.Args[0])
				}
			case tv.IsBuiltin():
				x.builtinCall(n, conv, box)
			default:
				sig, ok := coreSignature(tv.Type)
				if !ok {
					for _, a := range n.Args { // unknown callee: assume the worst
						box(info.TypeOf(a))
					}
					break
				}
				params := sig.Params()
				paramType := func(i int) types.Type {
					if sig.Variadic() && i >= params.Len()-1 {
						last := params.At(params.Len() - 1).Type()
						if n.Ellipsis.IsValid() {
							return last
						}
						if s, ok := last.Underlying().(*types.Slice); ok {
							return s.Elem()
						}
						return last
					}
					if i < params.Len() {
						return params.At(i).Type()
					}
					return nil
				}
				if len(n.Args) == 1 {
					if tuple, ok := info.TypeOf(n.Args[0]).(*types.Tuple); ok {
						for i := range tuple.Len() {
							conv(paramType(i), tuple.At(i).Type())
						}
						break
					}
				}
				for i, a := range n.Args {
					convExpr(paramType(i), a)
				}
			}

		case *ast.AssignStmt:
			if len(n.Lhs) == 1 || len(n.Lhs) == len(n.Rhs) || len(n.Rhs) == 1 {
				convList(len(n.Lhs), func(i int) types.Type { return x.lhsType(n.Lhs[i]) }, n.Rhs)
			}

		case *ast.ValueSpec:
			if n.Type != nil {
				to := info.TypeOf(n.Type)
				convList(len(n.Names), func(i int) types.Type {
					if n.Names[i].Name == "_" {
						return nil // the value is discarded
					}
					return to
				}, n.Values)
			}

		case *ast.ReturnStmt:
			if sig := enclosingSignature(info, stack); sig != nil {
				res := sig.Results()
				convList(res.Len(), func(i int) types.Type { return res.At(i).Type() }, n.Results)
			}

		case *ast.CompositeLit:
			x.compositeLit(n, convExpr, box)

		case *ast.SendStmt:
			if ch, ok := coreType(info.TypeOf(n.Chan)).(*types.Chan); ok {
				convExpr(ch.Elem(), n.Value)
			}

		case *ast.IndexExpr:
			if m, ok := coreType(info.TypeOf(n.X)).(*types.Map); ok {
				convExpr(m.Key(), n.Index)
			}

		case *ast.BinaryExpr:
			if n.Op == token.EQL || n.Op == token.NEQ {
				lt, rt := info.TypeOf(n.X), info.TypeOf(n.Y)
				conv(lt, rt)
				conv(rt, lt)
			}

		case *ast.SwitchStmt:
			if n.Tag != nil {
				tag := info.TypeOf(n.Tag)
				for _, c := range n.Body.List {
					for _, e := range c.(*ast.CaseClause).List {
						convExpr(tag, e)
					}
				}
			}

		case *ast.RangeStmt:
			if n.Tok == token.ASSIGN {
				for _, lhs := range []ast.Expr{n.Key, n.Value} {
					if lhs != nil && isInterface(x.lhsType(lhs)) {
						box(info.TypeOf(n.X))
					}
				}
			}
		}
		return true
	})
	return refs
}

// useObject records a reference to obj.
func (x *extractor) useObject(obj types.Object, add func(string)) {
	fn, ok := obj.(*types.Func)
	if !ok {
		add(x.objectNode(obj))
		return
	}
	fn = fn.Origin()
	sig := fn.Signature()
	recv := sig.Recv()
	if recv == nil {
		add(x.objectNode(fn))
		return
	}
	if isInterface(recv.Type()) || isTypeParam(recv.Type()) {
		// A call through an interface or a type parameter.
		add(x.shape(fn.Name(), sig, false))
		if named := namedOf(recv.Type()); named != nil {
			add(x.objectNode(named.Obj()))
		}
		return
	}
	add(x.objectNode(fn))
}

// shape returns the dispatch key of a method signature.
func (x *extractor) shape(name string, sig *types.Signature, concrete bool) string {
	var sb strings.Builder
	w := sigWriter{sb: &sb}
	if concrete && sig.RecvTypeParams().Len() > 0 {
		w.generic = true
	}
	w.tuple(sig.Params(), sig.Variadic())
	sb.WriteString("->")
	w.tuple(sig.Results(), false)
	text := sb.String()
	if w.generic {
		text = ""
	}
	return DispatchKey(name, sig.Params().Len(), sig.Results().Len(), text)
}

func (x *extractor) lhsType(e ast.Expr) types.Type {
	if id, ok := e.(*ast.Ident); ok {
		if id.Name == "_" {
			return nil
		}
		if obj := x.in.Info.Defs[id]; obj != nil {
			return obj.Type()
		}
	}
	return x.in.Info.TypeOf(e)
}

func (x *extractor) builtinCall(call *ast.CallExpr, conv func(to, from types.Type), box func(types.Type)) {
	info := x.in.Info
	id, _ := ast.Unparen(call.Fun).(*ast.Ident)
	if sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr); ok {
		id = sel.Sel // unsafe.X
	}
	if id == nil {
		return
	}
	switch id.Name {
	case "append":
		if len(call.Args) < 2 || call.Ellipsis.IsValid() {
			return
		}
		if s, ok := coreType(info.TypeOf(call.Args[0])).(*types.Slice); ok {
			for _, a := range call.Args[1:] {
				conv(s.Elem(), info.TypeOf(a))
			}
		}
	case "panic", "print", "println":
		for _, a := range call.Args {
			if t := info.TypeOf(a); t != nil && !isInterface(t) && !isTypeParam(t) {
				box(t)
			}
		}
	case "delete":
		if len(call.Args) == 2 {
			if m, ok := coreType(info.TypeOf(call.Args[0])).(*types.Map); ok {
				conv(m.Key(), info.TypeOf(call.Args[1]))
			}
		}
	}
}

func (x *extractor) compositeLit(lit *ast.CompositeLit, convExpr func(types.Type, ast.Expr), box func(types.Type)) {
	info := x.in.Info
	t := info.TypeOf(lit)
	if t == nil {
		return
	}
	if p, ok := coreType(t).(*types.Pointer); ok {
		t = p.Elem() // &T{} written as {} inside another literal
	}
	switch u := coreType(t).(type) {
	case *types.Struct:
		for i, elt := range lit.Elts {
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				if key, ok := kv.Key.(*ast.Ident); ok {
					if f, ok := info.Uses[key].(*types.Var); ok {
						convExpr(f.Type(), kv.Value)
						continue
					}
				}
				box(info.TypeOf(kv.Value)) // a key form this code does not know
				continue
			}
			if i < u.NumFields() {
				convExpr(u.Field(i).Type(), elt)
			}
		}
	case *types.Slice:
		x.elements(lit, nil, u.Elem(), convExpr)
	case *types.Array:
		x.elements(lit, nil, u.Elem(), convExpr)
	case *types.Map:
		x.elements(lit, u.Key(), u.Elem(), convExpr)
	default:
		for _, elt := range lit.Elts {
			box(info.TypeOf(elt))
		}
	}
}

func (x *extractor) elements(lit *ast.CompositeLit, key, elem types.Type, convExpr func(types.Type, ast.Expr)) {
	for _, elt := range lit.Elts {
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			if key != nil {
				convExpr(key, kv.Key)
			}
			elt = kv.Value
		}
		if _, nested := elt.(*ast.CompositeLit); nested && x.in.Info.TypeOf(elt) == nil {
			continue
		}
		convExpr(elem, elt)
	}
}

// hasEffects reports whether evaluating a package-level initialiser can do
// more than produce a value.
func (x *extractor) hasEffects(e ast.Expr) bool {
	info := x.in.Info
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		if found {
			return false
		}
		switch n := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.UnaryExpr:
			if n.Op == token.ARROW {
				found = true
			}
		case *ast.CallExpr:
			tv := info.Types[n.Fun]
			if tv.IsType() || tv.IsBuiltin() {
				break
			}
			var obj types.Object
			switch fun := ast.Unparen(n.Fun).(type) {
			case *ast.Ident:
				obj = info.Uses[fun]
			case *ast.SelectorExpr:
				obj = info.Uses[fun.Sel]
			}
			fn, ok := obj.(*types.Func)
			if !ok || fn.Pkg() == nil || fn.Signature().Recv() != nil || !isPureFunc(fn.Pkg().Path(), fn.Name()) {
				found = true
				break
			}
			if lazyFuncs[fn.Pkg().Path()+"."+fn.Name()] {
				break // stores its argument without calling it
			}
			// A pure function can still run workspace code it is handed:
			// a callback, or a method of an argument.
			for _, a := range n.Args {
				if !x.inert(info.TypeOf(a), 0) {
					found = true
				}
			}
		}
		return !found
	})
	return found
}

func (x *extractor) addTest(d *ast.FuncDecl) {
	name := d.Name.Name
	params := 0
	if d.Type.Params != nil {
		for _, f := range d.Type.Params.List {
			params += max(1, len(f.Names))
		}
	}
	var kind byte
	switch {
	case name == "TestMain" && params == 1:
		kind = 'M'
	case isTestName(name, "Test") && params == 1:
		kind = 'T'
	case isTestName(name, "Fuzz") && params == 1:
		kind = 'F'
	case isTestName(name, "Example") && params == 0:
		kind = 'E'
	default:
		return
	}
	t := Test{Name: name, Kind: kind}
	if kind == 'T' && d.Body != nil {
		t.Suites = x.suitesRun(d.Body)
	}
	x.out.Tests = append(x.out.Tests, t)
}

// inspectsSource reports whether using the package means reading Go source
// or the package graph from disk.
func inspectsSource(path string) bool {
	switch path {
	case "go/parser", "go/build", "go/importer":
		return true
	}
	rest, ok := strings.CutPrefix(path, "golang.org/x/tools/go/")
	return ok && !strings.HasPrefix(rest, "ast/") && !strings.HasPrefix(rest, "types/")
}

// namesGoFile reports whether s contains a name ending in ".go".
func namesGoFile(s string) bool {
	for i := 0; ; {
		j := strings.Index(s[i:], ".go")
		if j < 0 {
			return false
		}
		i += j + len(".go")
		if i == len(s) {
			return true
		}
		if c := s[i]; !('a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || c == '_') {
			return true
		}
	}
}

// isTestName applies the go command's rule: the prefix, then nothing or a
// character that is not a lower-case letter.
func isTestName(name, prefix string) bool {
	rest, ok := strings.CutPrefix(name, prefix)
	if !ok {
		return false
	}
	return rest == "" || !(rest[0] >= 'a' && rest[0] <= 'z')
}

// suitesRun finds the suite.Run calls in a test body whose suite type is
// known statically.
func (x *extractor) suitesRun(body *ast.BlockStmt) []Suite {
	info := x.in.Info
	var out []Suite
	ast.Inspect(body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) != 2 {
			return true
		}
		sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
		if !ok {
			return true
		}
		fn, ok := info.Uses[sel.Sel].(*types.Func)
		if !ok || fn.Name() != "Run" || fn.Pkg() == nil || !isSuitePackage(fn.Pkg().Path()) {
			return true
		}
		t := info.TypeOf(call.Args[1])
		named := namedOf(t)
		if named == nil || types.IsInterface(named) || !embedsSuite(named, map[types.Type]bool{}) {
			return true
		}
		node := x.objectNode(named.Obj())
		if node == "" {
			return true
		}
		s := Suite{Type: node}
		mset := types.NewMethodSet(types.NewPointer(named))
		for sel := range mset.Methods() {
			m, ok := sel.Obj().(*types.Func)
			if !ok || !strings.HasPrefix(m.Name(), "Test") {
				continue
			}
			s.Methods = append(s.Methods, SuiteMethod{Name: m.Name(), Node: x.objectNode(m)})
		}
		out = append(out, s)
		return true
	})
	return out
}

func isSuitePackage(path string) bool {
	return path == "github.com/stretchr/testify/suite" || strings.HasSuffix(path, "/github.com/stretchr/testify/suite")
}

// embedsSuite reports whether a struct type embeds testify's suite.Suite,
// directly or through other embedded structs.
func embedsSuite(t types.Type, seen map[types.Type]bool) bool {
	if seen[t] {
		return false
	}
	seen[t] = true
	if named := namedOf(t); named != nil {
		obj := named.Obj()
		if obj.Name() == "Suite" && obj.Pkg() != nil && isSuitePackage(obj.Pkg().Path()) {
			return true
		}
		t = named.Underlying()
	}
	st, ok := t.Underlying().(*types.Struct)
	if !ok {
		return false
	}
	for f := range st.Fields() {
		if f.Embedded() && embedsSuite(f.Type(), seen) {
			return true
		}
	}
	return false
}

func hasEmbedDirective(g *ast.CommentGroup) bool {
	if g == nil {
		return false
	}
	for _, c := range g.List {
		if strings.HasPrefix(c.Text, "//go:embed") {
			return true
		}
	}
	return false
}

// boxesTypeArgs reports whether instantiating obj may convert values of its
// type arguments to interfaces. Generic code in a few standard packages is
// known not to.
func boxesTypeArgs(obj types.Object) bool {
	if obj == nil || obj.Pkg() == nil {
		return true
	}
	switch obj.Pkg().Path() {
	case "slices", "maps", "cmp", "iter", "sync", "sync/atomic":
		return false
	}
	return true
}

func namedOf(t types.Type) *types.Named {
	for {
		switch u := types.Unalias(t).(type) {
		case *types.Pointer:
			t = u.Elem()
		case *types.Named:
			return u
		default:
			return nil
		}
	}
}

func isTypeParam(t types.Type) bool {
	_, ok := types.Unalias(t).(*types.TypeParam)
	return ok
}

// isInterface reports whether a value of type t is stored as an interface.
func isInterface(t types.Type) bool {
	return t != nil && !isTypeParam(t) && types.IsInterface(t)
}

// coreType is the underlying type, or for a type parameter the single
// underlying type of its type set.
func coreType(t types.Type) types.Type {
	if t == nil {
		return nil
	}
	u := t.Underlying()
	if iface, ok := u.(*types.Interface); ok && isTypeParam(t) {
		var core types.Type
		for i := range iface.NumEmbeddeds() {
			switch e := types.Unalias(iface.EmbeddedType(i)).(type) {
			case *types.Union:
				for j := range e.Len() {
					tu := e.Term(j).Type().Underlying()
					if core != nil && !types.Identical(core, tu) {
						return u
					}
					core = tu
				}
			default:
				if _, ok := e.Underlying().(*types.Interface); !ok {
					core = e.Underlying()
				}
			}
		}
		if core != nil {
			return core
		}
	}
	return u
}

func coreSignature(t types.Type) (*types.Signature, bool) {
	sig, ok := coreType(t).(*types.Signature)
	return sig, ok
}

func enclosingSignature(info *types.Info, stack []ast.Node) *types.Signature {
	for i := len(stack) - 1; i >= 0; i-- {
		switch n := stack[i].(type) {
		case *ast.FuncLit:
			sig, _ := info.TypeOf(n).(*types.Signature)
			return sig
		case *ast.FuncDecl:
			if fn, ok := info.Defs[n.Name].(*types.Func); ok {
				return fn.Signature()
			}
			return nil
		}
	}
	return nil
}

// purePackages are standard library packages whose package-level functions
// only compute a result from their arguments, apart from the listed names.
var purePackages = map[string][]string{
	"errors": nil, "regexp": nil, "strings": nil, "strconv": nil, "bytes": nil,
	"math": nil, "math/big": nil, "math/bits": nil, "unicode": nil, "unicode/utf8": nil,
	"slices": nil, "maps": nil, "sort": nil, "path": nil, "cmp": nil,
	"net/url": nil, "net/netip": nil, "encoding/hex": nil, "encoding/base64": nil,
	"path/filepath": {"Walk", "WalkDir", "Glob", "Abs", "EvalSymlinks"},
	"time":          {"Sleep", "AfterFunc", "After", "Tick", "NewTimer", "NewTicker", "Now", "Since", "Until"},
	"fmt":           {"Print", "Printf", "Println", "Fprint", "Fprintf", "Fprintln", "Scan", "Scanf", "Scanln", "Fscan", "Fscanf", "Fscanln", "Sscan", "Sscanf", "Sscanln"},
	"sync":          nil,
}

// lazyFuncs keep a function argument for later instead of calling it.
var lazyFuncs = map[string]bool{"sync.OnceFunc": true, "sync.OnceValue": true, "sync.OnceValues": true}

func isPureFunc(pkgPath, name string) bool {
	except, ok := purePackages[pkgPath]
	return ok && !slices.Contains(except, name)
}

// inert reports whether a value of type t can be handed to a pure function
// without that function being able to run workspace code through it.
func (x *extractor) inert(t types.Type, depth int) bool {
	if t == nil || depth > 8 {
		return false
	}
	switch t := types.Unalias(t).(type) {
	case *types.Basic:
		return true
	case *types.Named:
		obj := t.Obj()
		if types.IsInterface(t) || obj.Pkg() == nil || x.indexed(obj.Pkg().Path()) {
			return false
		}
		for ta := range t.TypeArgs().Types() {
			if !x.inert(ta, depth+1) {
				return false
			}
		}
		return true
	case *types.Pointer:
		return x.inert(t.Elem(), depth+1)
	case *types.Slice:
		return x.inert(t.Elem(), depth+1)
	case *types.Array:
		return x.inert(t.Elem(), depth+1)
	case *types.Map:
		return x.inert(t.Key(), depth+1) && x.inert(t.Elem(), depth+1)
	}
	return false
}
