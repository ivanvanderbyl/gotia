//go:build go1.27

package explain

import (
	"crypto/sha256"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/tools/go/packages"
	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"
)

// flowIndex belongs to one test binary. Use the augmented package first so
// internal tests and external callers refer to the same production objects.
type flowIndex struct {
	prog            *ssa.Program
	files           map[string]*ast.File
	owners          map[ast.Node]*ssa.Function
	refs            map[ast.Expr]ssa.Value
	constants       map[ast.Expr]*ssa.Const
	literals        map[*types.Var]string
	tables          map[*ast.RangeStmt]bool
	methods         map[*ast.SelectorExpr]bool
	rows            map[ssa.Value]rowInput
	calls           map[string][]ssa.CallInstruction
	sites           map[int]sink
	deps            map[string]string
	cache           map[flowContext]flowResult
	transfers       map[resultSlot]transfer
	effects         map[*ssa.Function]libraryEffect
	universeEscapes bool
}
type rowInput struct {
	name  string
	probe int
}
type flowContext struct {
	id    int
	stack string
}
type flowResult struct {
	inputs          []int
	key             string
	sources, issues []string
}

type sink struct {
	fn   *ssa.Function
	expr ast.Expr
}

func loadFlow(dir, path string, flags []string) (*flowIndex, error) {
	cfg := &packages.Config{Dir: dir, Tests: true, BuildFlags: flags, Mode: packages.LoadAllSyntax | packages.NeedModule | packages.NeedForTest,
		ParseFile: func(fs *token.FileSet, name string, src []byte) (*ast.File, error) {
			mode := parser.ParseComments | parser.SkipObjectResolution
			if strings.HasSuffix(name, "_test.go") {
				mode = parser.ParseComments
			}
			return parser.ParseFile(fs, name, src, mode)
		}}
	roots, err := packages.Load(cfg, path)
	if err != nil {
		return nil, err
	}
	var selected []*packages.Package
	for _, p := range roots {
		if p.IllTyped {
			return nil, fmt.Errorf("cannot analyse %s: %v", p.ID, p.Errors)
		}
		if p.ForTest == path {
			selected = append(selected, p)
		}
	}
	if len(selected) == 0 {
		return nil, fmt.Errorf("missing test variant of %s", path)
	}
	var local []*packages.Package
	packages.Visit(selected, func(p *packages.Package) bool {
		if p.ForTest != path && (p.Module == nil || !p.Module.Main) {
			return false
		}
		local = append(local, p)
		return true
	}, nil)
	prog, _ := ssautil.Packages(local, ssa.GlobalDebug|ssa.InstantiateGenerics)
	prog.Build()
	a := &flowIndex{
		prog: prog, effects: map[*ssa.Function]libraryEffect{}, transfers: map[resultSlot]transfer{},
		cache: map[flowContext]flowResult{}, literals: map[*types.Var]string{},
		constants: map[ast.Expr]*ssa.Const{}, files: map[string]*ast.File{},
		owners: map[ast.Node]*ssa.Function{}, refs: map[ast.Expr]ssa.Value{},
		tables: map[*ast.RangeStmt]bool{}, methods: map[*ast.SelectorExpr]bool{},
		rows: map[ssa.Value]rowInput{}, calls: map[string][]ssa.CallInstruction{},
		sites: map[int]sink{}, deps: map[string]string{},
	}
	for _, p := range local {
		a.indexGlobals(p)
		for sel, selection := range p.TypesInfo.Selections {
			if selection.Kind() == types.MethodVal {
				a.methods[sel] = true
			}
		}
		for e, t := range p.TypesInfo.Types {
			if t.Value != nil {
				a.constants[e] = ssa.NewConst(t.Value, t.Type)
			}
		}
		for _, file := range p.Syntax {
			name := prog.Fset.PositionFor(file.Pos(), false).Filename
			a.files[name] = file
			if strings.HasSuffix(name, "_test.go") {
				for node := range ast.Preorder(file) {
					if loop, ok := node.(*ast.RangeStmt); ok {
						if typ := p.TypesInfo.TypeOf(loop.X); typ != nil {
							switch typ.Underlying().(type) {
							case *types.Array, *types.Slice, *types.Map:
								a.tables[loop] = true
							}
						}
					}
				}
			}
			if p.PkgPath != path && p.PkgPath != path+"_test" {
				for _, imp := range file.Imports {
					if imp.Path.Value == "\"testing\"" || strings.Contains(imp.Path.Value, "/testify/") {
						a.deps[name] = p.PkgPath
					}
				}
			}
			for _, decl := range file.Decls {
				d, ok := decl.(*ast.FuncDecl)
				if !ok {
					continue
				}
				obj, _ := p.TypesInfo.Defs[d.Name].(*types.Func)
				if obj != nil && d.Name.Name != "init" {
					a.index(prog.FuncValue(obj))
				}
			}
		}
	}
	return a, nil
}

func (a *flowIndex) index(fn *ssa.Function) {
	if fn == nil || fn.Syntax() == nil || a.owners[fn.Syntax()] != nil {
		return
	}
	a.owners[fn.Syntax()] = fn
	for _, child := range fn.AnonFuncs {
		a.index(child)
	}
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			switch i := ins.(type) {
			case *ssa.DebugRef:
				a.refs[i.Expr] = i.X
				if s, ok := i.Expr.(*ast.SelectorExpr); ok && !a.methods[s] {
					if id, ok := s.X.(*ast.Ident); ok && rangeVariable(id) {
						// A row shortcut is valid only after installing a value probe.
						a.rows[i.X] = rowInput{s.Sel.Name, -1}
					}
				}
			case ssa.CallInstruction:
				pos := a.prog.Fset.Position(i.Common().Pos())
				k := fmt.Sprintf("%s:%d", filepath.Base(pos.Filename), pos.Line)
				a.calls[k] = append(a.calls[k], i)
			}
		}
	}
}

// Each frame binds formal parameters and closure cells to the caller's
// SSA values. A value in two calls to the same function has two identities.
type frame struct {
	fn         *ssa.Function
	site       ssa.CallInstruction
	parent     *frame
	args       []ssa.Value
	bindings   []ssa.Value
	captured   *frame
	receiver   node
	stored     bool        // callback reached through a constructor field
	edges      []node      // inputs at recursive calls
	callback   []ssa.Value // inputs to a library-supplied callback argument
	resultSlot int         // one-based, zero outside a return slice
}
type node struct {
	v ssa.Value
	f *frame
}

func (n node) resolve() node {
	for n.f != nil && n.f.parent != nil {
		var value ssa.Value
		parent := n.f.parent
		switch v := n.v.(type) {
		case *ssa.Parameter:
			if i := slices.Index(n.f.fn.Params, v); i >= 0 && i < len(n.f.args) {
				if i == 0 && n.f.receiver.v != nil {
					n = n.f.receiver
					continue
				}
				value = n.f.args[i]
			}
		case *ssa.FreeVar:
			if i := slices.Index(n.f.fn.FreeVars, v); i >= 0 && i < len(n.f.bindings) {
				value = n.f.bindings[i]
				parent = n.f.captured
			}
		}
		if value == nil {
			break
		}
		n = node{value, parent}
	}
	return n
}
func bind(fn *ssa.Function, site ssa.CallInstruction, parent *frame) *frame {
	c := site.Common()
	f := &frame{fn: fn, site: site, parent: parent, args: c.Args}
	if c.IsInvoke() {
		f.args = append([]ssa.Value{c.Value}, c.Args...)
	}
	target := projection(node{c.Value, parent})
	if box, ok := target.v.(*ssa.MakeInterface); ok && c.IsInvoke() {
		f.receiver = node{box.X, target.f}
	}
	if cl, ok := target.v.(*ssa.MakeClosure); ok {
		f.captured = target.f
		f.bindings = cl.Bindings
	}
	return f
}

// A call has one activation even when several result slots, guards or
// aliases reach it. Share that activation only within the same caller.
type activation struct {
	parent *frame
	site   ssa.CallInstruction
	fn     *ssa.Function
}

func (s *sliceFlow) enter(fn *ssa.Function, site ssa.CallInstruction, parent *frame) *frame {
	k := activation{parent, site, fn}
	if f := s.frames[k]; f != nil {
		return f
	}
	if s.frames == nil {
		s.frames = make(map[activation]*frame)
	}
	f := bind(fn, site, parent)
	s.frames[k] = f
	return f
}

const flowBudget = 12000

type sliceFlow struct {
	frames    map[activation]*frame
	callbacks map[node]*ssa.Function
	closures  map[node][]*frame
	*flowIndex
	memo            map[node]string
	active          map[node]bool
	sources, issues map[string]bool
	inputs          map[int]bool
	steps           int
	applied         map[application]string
}

func digest(parts ...string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(parts, "\x00"))))[:24]
}

// Match only executed call chains. A helper can be used by many tests and
// even by unrelated branches of the same test.
func (s *sliceFlow) caller(fn *ssa.Function, stack []string) *frame {
	f := &frame{fn: fn}
	if fn == nil || len(stack) == 0 {
		return f
	}
	var match ssa.CallInstruction
	for _, site := range s.calls[stack[0]] {
		c := site.Common()
		callee := c.StaticCallee()
		if callee != fn && (callee == nil || callee.Origin() != fn) {
			if callee != nil || c.IsInvoke() && c.Method.Name() != fn.Name() || !c.IsInvoke() && !types.Identical(c.Signature(), fn.Signature) {
				continue
			}
		}
		if match != nil {
			s.issues["ambiguous helper calls on one line"] = true
			return f
		}
		match = site
	}
	if match == nil {
		return f
	}
	return bind(fn, match, s.caller(match.Parent(), stack[1:]))
}

func (a *flowIndex) analyse(id int, context string) flowResult {
	k := flowContext{id, context}
	if r, ok := a.cache[k]; ok {
		return r
	}
	var stack []string
	if context != "" {
		stack = strings.Split(context, "\x00")
	}
	s := &sliceFlow{flowIndex: a, inputs: map[int]bool{}, memo: map[node]string{}, active: map[node]bool{}, sources: map[string]bool{}, issues: map[string]bool{}}
	site := a.sites[id]
	f := s.caller(site.fn, stack)
	key := s.expr(site.expr, f)
	r := flowResult{
		key: key, inputs: slices.Sorted(maps.Keys(s.inputs)),
		sources: slices.Sorted(maps.Keys(s.sources)), issues: slices.Sorted(maps.Keys(s.issues)),
	}
	a.cache[k] = r
	return r
}

// Conditions can be compiled directly into control-flow edges (&&, !).
// Reconstitute the operator tree and use SSA at the leaves.
func (s *sliceFlow) expr(e ast.Expr, f *frame) string {
	e = ast.Unparen(e)
	switch x := e.(type) {
	case *ast.BinaryExpr:
		return digest(x.Op.String(), s.expr(x.X, f), s.expr(x.Y, f))
	case *ast.UnaryExpr:
		return digest(x.Op.String(), s.expr(x.X, f))
	}
	if c := s.constants[e]; c != nil {
		return s.value(node{c, f})
	}
	if v := s.refs[e]; v != nil {
		return s.value(node{v, f})
	}
	switch x := e.(type) {
	case *ast.CallExpr:
		args := []string{assertionKey(x.Fun, map[ast.Expr]bool{})}
		for _, arg := range x.Args {
			args = append(args, s.expr(arg, f))
		}
		return digest(args...)
	case *ast.Ident, *ast.BasicLit:
	default:
		s.issues["missing SSA expression"] = true
	}
	return assertionKey(e, map[ast.Expr]bool{})
}

func (s *sliceFlow) value(n node) string {
	n = n.resolve()
	if n.v == nil {
		return "nil"
	}
	if input, ok := s.rows[n.v]; ok {
		s.inputs[input.probe] = true
		return digest("row", input.name)
	}
	// Constants and package objects are independent of the calling context.
	switch n.v.(type) {
	case *ssa.Const, *ssa.Builtin, *ssa.Function, *ssa.Global:
		n.f = nil
	}
	if k := s.memo[n]; k != "" {
		return k
	}
	if s.active[n] {
		return digest("loop", n.v.Type().String())
	}
	s.steps++
	if s.steps > flowBudget || len(s.active) > 160 {
		s.issues["data flow budget exceeded"] = true
		return "limit"
	}
	s.active[n] = true
	key := s.visit(n)
	delete(s.active, n)
	s.memo[n] = key
	return key
}
func (s *sliceFlow) visit(n node) string {
	sub := func(v ssa.Value) string { return s.value(node{v, n.f}) }
	switch v := n.v.(type) {
	case *ssa.Const:
		if v.Value != nil {
			return digest("constant", v.Type().String(), v.Value.ExactString())
		}
		return digest("zero", v.Type().String())
	case *ssa.Function:
		return digest("function", v.String())
	case *ssa.Builtin:
		return digest("builtin", v.Name())
	case *ssa.Global:
		if obj, ok := v.Object().(*types.Var); ok && s.literals[obj] != "" {
			s.sources[v.String()+" (read-only)"] = true
			return digest("literal", v.String(), s.literals[obj])
		}
		switch v.String() {
		case "io.EOF", "io/fs.ErrNotExist", "io/fs.ErrExist", "io/fs.ErrPermission", "os.ErrNotExist":
		default:
			s.issues["mutable global "+v.String()] = true
		}
		return digest("global", v.String())
	case *ssa.FreeVar:
		// A t.Run closure executes on another stack. Its lexical parent
		// supplies the captured cells even when it is not a runtime caller.
		if fn := v.Parent(); fn.Parent() != nil {
			for _, b := range fn.Parent().Blocks {
				for _, ins := range b.Instrs {
					if cl, ok := ins.(*ssa.MakeClosure); ok && cl.Fn == fn {
						if n.f.captured == nil {
							n.f.captured = &frame{fn: fn.Parent()}
						}
						return s.value(node{cl.Bindings[slices.Index(fn.FreeVars, v)], n.f.captured})
					}
				}
			}
		}
		s.issues["unresolved closure capture"] = true
		return digest(v.Name())
	case *ssa.Parameter:
		if len(n.f.callback) > 0 {
			parts := []string{"callback", v.Type().String(), fmt.Sprint(slices.Index(v.Parent().Params, v))}
			for _, arg := range n.f.callback {
				parts = append(parts, s.value(node{arg, n.f.parent}))
			}
			return digest(parts...)
		}
		if !strings.HasPrefix(v.Parent().Name(), "Test") && v.Type().String() != "*testing.T" {
			s.issues["unbound parameter in "+v.Parent().String()] = true
		}
		return digest("parameter", v.Type().String(), fmt.Sprint(slices.Index(v.Parent().Params, v)))
	case *ssa.Call:
		return s.result(n.f, v, 0)
	case *ssa.Extract:
		if c, ok := v.Tuple.(*ssa.Call); ok {
			return s.result(n.f, c, v.Index)
		}
		return digest("slot", fmt.Sprint(v.Index), sub(v.Tuple))
	case *ssa.Field:
		s.field(v.X.Type(), v.Field)
		if origin := projection(n); origin != n {
			return digest("field", v.Type().String(), fmt.Sprint(v.Field), s.value(origin))
		}
		return digest("field", fmt.Sprint(v.Field), sub(v.X))
	case *ssa.FieldAddr:
		s.field(v.X.Type(), v.Field)
		return digest("field address", fmt.Sprint(v.Field), sub(v.X))
	case *ssa.BinOp:
		return digest(v.Op.String(), sub(v.X), sub(v.Y))
	case *ssa.UnOp:
		if v.Op == token.MUL {
			if g, ok := v.X.(*ssa.Global); ok && g.String() == "go/types.Universe" && !s.universeEscapes {
				s.sources["go/types.Universe (lookup)"] = true
				return digest("scope", g.String())
			}
			if addr, ok := v.X.(*ssa.FieldAddr); ok {
				if val := storedField(addr.X, addr.Field, v, n.f); val.v != nil {
					s.field(addr.X.Type(), addr.Field)
					return digest("field", v.Type().String(), fmt.Sprint(addr.Field), s.value(val))
				}
				if val := singleDefinition(addr.X, v); val != nil {
					s.field(addr.X.Type(), addr.Field)
					return digest("field", fmt.Sprint(addr.Field), sub(val))
				}
			}
			if val := singleDefinition(v.X, v); val != nil {
				return sub(val)
			}
			if _, local := v.X.(*ssa.Alloc); local {
				return digest("*", s.memory(node{v.X, n.f}, v))
			}
		}
		if v.Op == token.ARROW {
			if key, ok := s.receive(v, n.f); ok {
				return key
			}
			if key, ok := s.joinedReceive(v, n.f); ok {
				return key
			}
			s.issues["channel receive"] = true
		}
		return digest(v.Op.String(), sub(v.X))
	case *ssa.Alloc, *ssa.MakeMap, *ssa.MakeSlice:
		return s.memory(n, nil)
	case *ssa.Phi:
		args := []string{"phi"}
		for i, edge := range v.Edges {
			args = append(args, sub(edge), s.guards(v.Block().Preds[i], n.f))
		}
		return digest(args...)
	}
	args := []string{fmt.Sprintf("%T", n.v), n.v.Type().String()}
	if ins, ok := n.v.(ssa.Instruction); ok {
		for _, op := range ins.Operands(nil) {
			if *op != nil {
				args = append(args, sub(*op))
			}
		}
	} else {
		s.issues["unsupported SSA value"] = true
	}
	return digest(args...)
}

func (s *sliceFlow) field(t types.Type, index int) {
	if ptr, ok := t.Underlying().(*types.Pointer); ok {
		t = ptr.Elem()
	}
	if st, ok := t.Underlying().(*types.Struct); ok && index < st.NumFields() {
		if named, ok := types.Unalias(t).(*types.Named); ok {
			s.sources[named.String()+"."+st.Field(index).Name()] = true
		}
	}
}

func (s *sliceFlow) guards(b *ssa.BasicBlock, f *frame) string {
	var keys []string
	for d := b.Idom(); d != nil; d = d.Idom() {
		if cond, ok := d.Instrs[len(d.Instrs)-1].(*ssa.If); ok {
			for i, succ := range d.Succs {
				if succ.Dominates(b) {
					keys = append(keys, fmt.Sprint(i), s.value(node{cond.Cond, f}))
				}
			}
		}
	}
	return digest(keys...)
}

// Resolve indirect calls when the current bindings identify a single target.
func (s *sliceFlow) target(c *ssa.CallCommon, f *frame) *ssa.Function {
	if fn := c.StaticCallee(); fn != nil {
		return fn
	}
	if fn := s.callbacks[node{c.Value, f}]; fn != nil {
		return fn
	}
	n := projection(node{c.Value, f})
	if c.IsInvoke() {
		if box, ok := n.v.(*ssa.MakeInterface); ok {
			return s.prog.LookupMethod(box.X.Type(), c.Method.Pkg(), c.Method.Name())
		}
		return nil
	}
	switch v := n.v.(type) {
	case *ssa.Function:
		return v
	case *ssa.MakeClosure:
		return v.Fn.(*ssa.Function)
	}
	return nil
}

func (s *sliceFlow) result(parent *frame, call *ssa.Call, slot int) string {
	c := call.Common()
	fn := s.target(c, parent)
	name := ""
	switch {
	case fn != nil:
		name = fn.String()
	case c.IsInvoke():
		name = c.Method.FullName()
		if key, ok := s.hashSnapshot(call, parent, slot); ok {
			return key
		}
		s.issues["unresolved dispatch "+name] = true
	default:
		if _, ok := c.Value.(*ssa.Builtin); !ok {
			s.issues["unresolved function value"] = true
		}
		name = c.Value.Name()
	}
	label := fmt.Sprintf("%s result[%d]", name, slot)
	parts := []string{label}
	if fn != nil && len(fn.Blocks) > 0 {
		f := s.enter(fn, call, parent)
		prior := f.resultSlot
		f.resultSlot = slot + 1
		defer func() { f.resultSlot = prior }()
		var recursive *frame
		for prev := parent; prev != nil; prev = prev.parent {
			if prev.fn == fn {
				recursive = prev
				break
			}
		}
		if recursive == nil {
			if key, ok := s.apply(resultSlot{fn, slot}, f); ok {
				return key
			}
			return s.returnKey(f, slot)
		} else if recursive.resultSlot == slot+1 && recursiveValue(fn, map[*ssa.Function]bool{}) {
			s.sources[label+" (recursive)"] = true
			parts = append(parts, "recursive")
			for _, arg := range f.args {
				parts = append(parts, s.value(node{arg, parent}))
			}
			return digest(parts...)
		} else {
			s.issues["recursive call "+name] = true
		}
	}
	// Opaque calls retain argument order, receiver and result slot.
	if fn != nil || c.IsInvoke() {
		s.sources[label+" (opaque)"] = true
	}
	if c.IsInvoke() {
		parts = append(parts, s.value(node{c.Value, parent}))
	}
	for i, arg := range c.Args {
		if _, local := arg.(*ssa.Alloc); local && i == 0 && (bufferSnapshot(name) || name == "(*go/scanner.Scanner).Scan") {
			parts = append(parts, s.memory(node{arg, parent}, call))
			continue
		}
		parts = append(parts, s.value(node{arg, parent}))
	}
	return digest(parts...)
}

func (s *sliceFlow) returnKey(f *frame, slot int) string {
	fn := f.fn
	label := fmt.Sprintf("%s result[%d]", fn, slot)
	test := strings.HasSuffix(s.prog.Fset.Position(fn.Pos()).Filename, "_test.go")
	var parts []string
	if !test {
		s.sources[label] = true
		parts = append(parts, label)
	}
	returns := 0
	for _, b := range fn.Blocks {
		if r, ok := b.Instrs[len(b.Instrs)-1].(*ssa.Return); ok && slot < len(r.Results) {
			returns++
			parts = append(parts, s.value(node{r.Results[slot], f}))
			if guard := s.guards(b, f); guard != digest() {
				parts = append(parts, guard)
			}
		}
	}
	if returns == 0 {
		s.issues["missing return in "+fn.String()] = true
	}
	if test && len(parts) == 1 {
		return parts[0]
	}
	return digest(parts...)
}

// All captured cells share the same set of invocations. Resolve them
// once per closure allocation in its enclosing activation.
func (s *sliceFlow) invocations(cl *ssa.MakeClosure, env *frame) []*frame {
	k := node{cl, env}
	if frames, ok := s.closures[k]; ok {
		return frames
	}
	if s.closures == nil {
		s.closures = make(map[node][]*frame)
	}
	s.closures[k] = nil
	frames := s.closureFrames(cl, env, k, 0)
	s.closures[k] = frames
	return frames
}

// Closures can call another closure captured from an outer scope.
// Keep the call argument frame separate from the captured environment.
func (s *sliceFlow) closureFrames(v ssa.Value, env *frame, target node, depth int) []*frame {
	if depth > 32 || s.steps > flowBudget {
		s.issues["closure budget exceeded"] = true
		return nil
	}
	s.steps++
	var frames []*frame
	for _, use := range *v.Referrers() {
		switch u := use.(type) {
		case *ssa.MakeInterface:
			frames = append(frames, s.closureFrames(u, env, target, depth+1)...)
		case *ssa.ChangeType:
			frames = append(frames, s.closureFrames(u, env, target, depth+1)...)
		case *ssa.Store:
			if _, ok := u.Addr.(*ssa.Alloc); ok && u.Val == v {
				frames = append(frames, s.closureFrames(u.Addr, env, target, depth+1)...)
			} else if u.Val == v {
				frames = append(frames, typeCheckCallbacks(u, env, target)...)
			}
		case *ssa.UnOp:
			if u.Op == token.MUL {
				frames = append(frames, s.closureFrames(u, env, target, depth+1)...)
			}
		case *ssa.MakeClosure:
			for i, b := range u.Bindings {
				if b != v {
					continue
				}
				for _, outer := range s.closureFrames(u, env, node{u, env}, depth+1) {
					frames = append(frames, s.closureFrames(outer.fn.FreeVars[i], outer, target, depth+1)...)
				}
			}
		case ssa.CallInstruction:
			cl, ok := target.v.(*ssa.MakeClosure)
			if !ok {
				continue
			}
			fn := cl.Fn.(*ssa.Function)
			switch {
			case u.Common().Value == v:
				cf := s.enter(fn, u, env)
				cf.captured = target.f
				cf.bindings = cl.Bindings
				frames = append(frames, cf)
			case u.Common().StaticCallee() != nil && u.Common().StaticCallee().String() == "(*go/scanner.Scanner).Init" && len(u.Common().Args) == 5 && u.Common().Args[3] == v:
				// Scanner supplies a token position and a diagnostic for
				// this source file. Both depend on the scan inputs.
				frames = append(frames, &frame{fn: fn, parent: env, captured: target.f, bindings: cl.Bindings, callback: u.Common().Args[1:3]})
			case fn.Synthetic == "range-over-func yield":
				// Iterator results depend on the input sequence.
				cf := &frame{fn: fn, parent: env, captured: target.f, bindings: cl.Bindings}
				for range fn.Params {
					cf.args = append(cf.args, u.Common().Value)
				}
				frames = append(frames, cf)
			default:
				if call, ok := u.(*ssa.Call); ok && syncCallback(call, cl) {
					cf := s.enter(fn, call, env)
					cf.args = nil
					cf.captured, cf.bindings = target.f, cl.Bindings
					frames = append(frames, cf)
				} else if call, ok := u.(*ssa.Call); ok && len(fn.Params) > 0 {
					frames = append(frames, s.storedCallback(call, v, env, target)...)
				}
			}
		}
	}
	return frames
}

// Follow the def-use chain of an allocation through aliases and into
// callees. Each edge retains the field or index being written. Stores
// are may-definitions, including alternative paths through a branch.
func (s *sliceFlow) memory(root node, read ssa.Instruction) string {
	before := beforeRead(read)
	parts := []string{"memory", root.v.Type().String()}
	seen := map[node]bool{}
	var walk func(node, string, int)
	walk = func(n node, path string, depth int) {
		if seen[n] || n.v.Referrers() == nil {
			return
		}
		seen[n] = true
		s.steps++
		if depth > 48 || s.steps > flowBudget {
			s.issues["alias budget exceeded"] = true
			return
		}
		sub := func(v ssa.Value) string { return s.value(node{v, n.f}) }
		next := func(v ssa.Value, suffix string) { walk(node{v, n.f}, path+suffix, depth+1) }
		for _, ref := range *n.v.Referrers() {
			if n.f == root.f && !before(ref) {
				continue
			}
			switch r := ref.(type) {
			case *ssa.Store:
				if r.Addr == n.v {
					parts = append(parts, digest(path, sub(r.Val), s.guards(r.Block(), n.f)))
				}
			case *ssa.MapUpdate:
				if r.Map == n.v {
					parts = append(parts, digest(path, sub(r.Key), sub(r.Value), s.guards(r.Block(), n.f)))
				}
			case *ssa.FieldAddr:
				next(r, fmt.Sprintf(".%d", r.Field))
			case *ssa.IndexAddr:
				next(r, "["+sub(r.Index)+"]")
			case *ssa.MakeClosure:
				// Writes through a captured pointer can occur outside the
				// lexical scope of the allocation.
				for i, binding := range r.Bindings {
					if binding != n.v {
						continue
					}
					fn := r.Fn.(*ssa.Function)
					contexts := s.invocations(r, n.f)
					for _, cf := range contexts {
						if cf.stored {
							for current := cf; current != nil && current != cf.captured; current = current.parent {
								if current.site != nil {
									parts = append(parts, s.guards(current.site.Block(), current.parent))
								}
							}
						}
						for _, edge := range cf.edges {
							parts = append(parts, s.value(edge))
						}
						walk(node{fn.FreeVars[i], cf}, path, depth+1)
					}
					if len(contexts) == 0 {
						cf := &frame{fn: fn, parent: n.f, captured: n.f, bindings: r.Bindings}
						walk(node{fn.FreeVars[i], cf}, path, depth+1)
					}
				}
			case *ssa.ChangeType, *ssa.Convert, *ssa.Slice, *ssa.Phi, *ssa.MakeInterface, *ssa.ChangeInterface:
				next(r.(ssa.Value), "")
			case ssa.CallInstruction:
				c := r.Common()
				fn := s.target(c, n.f)
				if _, ok := r.(*ssa.Go); ok {
					s.issues["concurrent pointer access"] = true
				}
				if effect, ok := s.bufferEffect(n, r, fn, path, func(use ssa.Instruction) bool { return n.f != root.f || before(use) }); ok {
					if effect != "" {
						parts = append(parts, digest(instructionOrder(r), effect))
					}
					continue
				}
				if fn == nil || len(fn.Blocks) == 0 {
					if effect, ok := s.libraryWrite(n, r, fn, path); ok {
						if effect != "" {
							parts = append(parts, effect)
						}
						continue
					}
					if _, builtin := c.Value.(*ssa.Builtin); !builtin && !readOnly(fn) {
						name := "dynamic call"
						if fn != nil {
							name = fn.String()
						}
						s.issues["pointer passed to opaque call "+name] = true
					}
					continue
				}
				f := s.enter(fn, r, n.f)
				for i, arg := range f.args {
					if arg == n.v && i < len(fn.Params) {
						cycle := false
						for prev := n.f; prev != nil; prev = prev.parent {
							if prev.fn == fn {
								cycle = true
								break
							}
						}
						if cycle {
							s.issues["recursive alias "+fn.String()] = true
							continue
						}
						walk(node{fn.Params[i], f}, path, depth+1)
					}
				}
			}
		}
	}
	walk(root, "", 0)
	return digest(parts...)
}

// SSA leaves addressable structs in memory. Fold a single dominating
// assignment only if all other uses are reads. This makes q.F and f().F
// comparable without discarding writes through escaped pointers.
func singleDefinition(ptr ssa.Value, load *ssa.UnOp) ssa.Value {
	alloc, ok := ptr.(*ssa.Alloc)
	if !ok {
		return nil
	}
	var store *ssa.Store
	for _, ins := range *alloc.Referrers() {
		switch i := ins.(type) {
		case *ssa.DebugRef:
		case *ssa.UnOp:
			if i.Op != token.MUL {
				return nil
			}
		case *ssa.FieldAddr:
			for _, use := range *i.Referrers() {
				if _, ok := use.(*ssa.DebugRef); ok {
					continue
				}
				if read, ok := use.(*ssa.UnOp); !ok || read.Op != token.MUL {
					return nil
				}
			}
		case *ssa.Store:
			if i.Addr != ptr || store != nil {
				return nil
			}
			store = i
		default:
			return nil
		}
	}
	return dominatingStore(store, load)
}

// These library operations inspect their container arguments. Do not
// assume the same of arbitrary functions with similar unqualified names.
func readOnly(fn *ssa.Function) bool {
	if fn == nil {
		return false
	}
	if fn.Origin() != nil {
		fn = fn.Origin()
	}
	switch fn.String() {
	case "fmt.Errorf", "fmt.Sprintf", "encoding/json.Marshal", "encoding/json/v2.Marshal", "slices.Concat", "slices.Values", "strings.Join", "strings.NewReader", "bytes.Equal", "bytes.Compare", "bytes.Contains",
		"slices.Equal", "slices.EqualFunc", "slices.Contains", "slices.Index", "slices.Clone",
		"maps.Equal", "maps.EqualFunc", "maps.Clone", "reflect.DeepEqual",
		"path/filepath.Join", "path.Join", "os.ReadFile", "os.WriteFile",
		"(*testing.common).Fatal", "(*testing.common).Fatalf", "(*testing.common).Error", "(*testing.common).Errorf":
		return true
	}
	return false
}
