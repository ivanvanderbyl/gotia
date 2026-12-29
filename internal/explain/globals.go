//go:build go1.27

package explain

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"

	"golang.org/x/tools/go/packages"
	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/types/typeutil"
)

// Discover candidates before checking consumers, including external tests
// which can reassign exported error sentinels in the same test binary.
func (a *flowIndex) indexGlobals(modules []*packages.Package) {
	sentinels := map[*types.Var]bool{}
	patterns := map[*types.Var]bool{}
	builders := map[*types.Var][]*types.Var{}
	for _, p := range modules {
		info := p.TypesInfo
		for _, init := range info.InitOrder {
			if len(init.Lhs) != 1 {
				continue
			}
			obj, value := init.Lhs[0], init.Rhs
			switch {
			case constantCall(info, value, "errors.New"):
				sentinels[obj] = true
			case obj.Exported() || (p.Module != nil && !p.Module.Main):
				continue
			case constantCall(info, value, "regexp.MustCompile") && obj.Type().String() == "*regexp.Regexp":
				patterns[obj] = true
			case !literalData(info, value, obj.Type()) && !patternList(info, value):
				deps, ok := a.tableBuilder(info, obj, value)
				if !ok {
					continue
				}
				builders[obj] = deps
			}
			a.literals[obj] = syntaxKey(value)
		}
	}
	for _, p := range modules {
		info := p.TypesInfo
		for _, file := range p.Syntax {
			ast.PreorderStack(file, nil, func(n ast.Node, stack []ast.Node) bool {
				id, ok := n.(*ast.Ident)
				if !ok {
					return true
				}
				obj, ok := info.Uses[id].(*types.Var)
				if ok && obj.Pkg() != nil && obj.Pkg().Path() == "go/types" && obj.Name() == "Universe" && obj.Parent() == obj.Pkg().Scope() {
					// The predeclared scope is a stable input only when every
					// reference in the workspace is a direct lookup.
					if !lookupOnly(info, id, stack) {
						a.universeEscapes = true
					}
				}
				if !ok || a.literals[obj] == "" {
					return true
				}
				var safe bool
				switch {
				case patterns[obj]:
					safe = readOnlyMethod(info, id, stack) || patternAlias(info, id, stack)
				case patternSlice(obj.Type()) || obj.Type().String() == "[]*net.IPNet":
					if loop, ok := stack[len(stack)-1].(*ast.RangeStmt); ok && loop.X == id && loop.Tok == token.DEFINE {
						safe = readOnlyElements(info, loop.Value, loop.Body)
					}
				default:
					safe = a.readUse(info, obj, id, stack, sentinels[obj])
				}
				if !safe {
					delete(a.literals, obj)
				}
				return true
			})
		}
	}
	for obj, deps := range builders {
		for _, dep := range deps {
			if a.literals[dep] == "" {
				delete(a.literals, obj)
				break
			}
		}
	}
}

func constantCall(info *types.Info, e ast.Expr, name string) bool {
	call, ok := ast.Unparen(e).(*ast.CallExpr)
	if !ok || len(call.Args) != 1 || info.Types[call.Args[0]].Value == nil {
		return false
	}
	fn := typeutil.StaticCallee(info, call)
	return fn != nil && fn.FullName() == name
}

func patternSlice(t types.Type) bool {
	sl, ok := t.Underlying().(*types.Slice)
	return ok && sl.Elem().String() == "*regexp.Regexp"
}

func patternList(info *types.Info, e ast.Expr) bool {
	lit, ok := e.(*ast.CompositeLit)
	if !ok || !patternSlice(info.TypeOf(e)) {
		return false
	}
	for _, item := range lit.Elts {
		if !constantCall(info, item, "regexp.MustCompile") {
			return false
		}
	}
	return true
}

// Only direct observations are allowed. Longest, UnmarshalText, copies
// of the pointer or a callback which could retain it revoke the proof.
func readOnlyMethod(info *types.Info, id *ast.Ident, stack []ast.Node) bool {
	if len(stack) < 2 {
		return false
	}
	sel, ok := stack[len(stack)-1].(*ast.SelectorExpr)
	call, direct := stack[len(stack)-2].(*ast.CallExpr)
	if !ok || !direct || call.Fun != sel || sel.X != id || info.Selections[sel] == nil {
		return false
	}
	if info.TypeOf(id).String() == "*net.IPNet" {
		return sel.Sel.Name == "Contains"
	}
	switch sel.Sel.Name {
	case "Match", "MatchString", "FindString", "FindStringIndex", "FindStringSubmatch", "FindStringSubmatchIndex", "FindAllString", "FindAllStringIndex", "FindAllStringSubmatch", "FindAllStringSubmatchIndex", "Split", "ReplaceAllString", "ReplaceAllStringFunc", "ReplaceAllLiteralString", "String":
		return true
	}
	return false
}

// A local pointer can select between several patterns. Inspect all of
// its uses, including captured references, before accepting an alias.
func patternAlias(info *types.Info, id *ast.Ident, stack []ast.Node) bool {
	a, ok := stack[len(stack)-1].(*ast.AssignStmt)
	if !ok || len(a.Rhs) != 1 || len(a.Lhs) != 1 || a.Rhs[0] != id {
		return false
	}
	for _, n := range stack {
		if f, ok := n.(*ast.FuncDecl); ok {
			target, ok := a.Lhs[0].(*ast.Ident)
			if !ok {
				return false
			}
			obj := info.ObjectOf(target)
			return obj != nil && obj.Pos() > f.Body.Pos() && obj.Pos() < f.Body.End() && readOnlyElements(info, target, f.Body)
		}
	}
	return false
}

func readOnlyElements(info *types.Info, expr ast.Expr, body *ast.BlockStmt) bool {
	id, ok := expr.(*ast.Ident)
	if !ok {
		return false
	}
	obj := info.ObjectOf(id)
	if obj == nil || obj.Pkg() == nil || obj.Parent() == obj.Pkg().Scope() || (obj.Type().String() != "*regexp.Regexp" && obj.Type().String() != "*net.IPNet") {
		return false
	}
	valid := true
	ast.PreorderStack(body, nil, func(n ast.Node, stack []ast.Node) bool {
		if use, ok := n.(*ast.Ident); ok && info.Uses[use] == obj && !readOnlyMethod(info, use, stack) {
			if assign, ok := stack[len(stack)-1].(*ast.AssignStmt); ok && slices.Contains(assign.Lhs, ast.Expr(use)) {
				return true
			}
			valid = false
		}
		return valid
	})
	return valid
}

func literalData(info *types.Info, e ast.Expr, t types.Type) bool {
	basic := func(t types.Type) bool {
		b, ok := types.Unalias(t).(*types.Basic)
		return ok && b.Kind() != types.UnsafePointer
	}
	if basic(t) {
		return info.Types[e].Value != nil
	}
	if call, ok := e.(*ast.CallExpr); ok && info.Types[call.Fun].IsType() && len(call.Args) == 1 && info.Types[call.Args[0]].Value != nil && t.String() == "[]byte" {
		return true
	}
	lit, ok := ast.Unparen(e).(*ast.CompositeLit)
	if !ok {
		return false
	}
	switch typ := t.Underlying().(type) {
	case *types.Map:
		if !basic(typ.Key()) || !basic(typ.Elem()) {
			return false
		}
	case *types.Slice:
		if !basic(typ.Elem()) {
			return false
		}
	default:
		return false
	}
	for _, item := range lit.Elts {
		if pair, ok := item.(*ast.KeyValueExpr); ok {
			if info.Types[pair.Key].Value == nil {
				return false
			}
			item = pair.Value
		}
		if info.Types[item].Value == nil {
			return false
		}
	}
	return true
}

func (a *flowIndex) readUse(info *types.Info, obj *types.Var, id *ast.Ident, stack []ast.Node, sentinel bool) bool {
	_, scalar := obj.Type().Underlying().(*types.Basic)
	scalar = scalar || sentinel
	var expr ast.Expr = id
	for _, parent := range slices.Backward(stack) {
		switch x := parent.(type) {
		case *ast.ParenExpr:
			expr = x
			continue
		case *ast.SelectorExpr:
			if sentinel && x.Sel == id {
				expr = x
				continue
			}
			return scalar
		case *ast.AssignStmt:
			return scalar && expr.Pos() > x.TokPos
		case *ast.RangeStmt:
			return expr == x.X
		case *ast.IncDecStmt:
			return false
		case *ast.UnaryExpr:
			return scalar && x.Op != token.AND
		case *ast.IndexExpr:
			if scalar {
				return true
			}
			if x.X != expr {
				return false
			}
			expr = x
			scalar = true // element is a primitive, but it may still be written
			continue
		case *ast.CallExpr:
			if scalar {
				return true
			}
			switch fun := ast.Unparen(x.Fun).(type) {
			case *ast.Ident:
				if b, ok := info.Uses[fun].(*types.Builtin); ok {
					return b.Name() == "len" || b.Name() == "cap" || (b.Name() == "append" && x.Args[0] != expr)
				}
				// A fixture may be passed to a helper which only ranges
				// over it. Inspect the callee before treating it as shared.
				if f, ok := info.Uses[fun].(*types.Func); ok && !f.Signature().Variadic() {
					fn := a.prog.FuncValue(f)
					i := slices.Index(x.Args, expr)
					return fn != nil && len(fn.Blocks) > 0 && i >= 0 && i < len(fn.Params) && readsContainer(fn.Params[i])
				}
			case *ast.SelectorExpr:
				if f, ok := info.Uses[fun.Sel].(*types.Func); ok {
					switch f.FullName() {
					case "strings.Join", "bytes.HasPrefix", "bytes.HasSuffix", "slices.Contains", "slices.ContainsFunc", "slices.Equal", "slices.Clone", "maps.Clone", "maps.Equal":
						return true
					}
				}
			}
			return false
		default:
			return scalar
		}
	}
	return false
}

// Only primitive elements reach this check, so lookups and iteration
// cannot pass a mutable reference to the underlying container.
func readsContainer(p *ssa.Parameter) bool {
	for use := range uses(p) {
		switch i := use.(type) {
		case *ssa.Range, *ssa.Lookup, *ssa.Index:
		case *ssa.IndexAddr:
			for ref := range uses(i) {
				if load, ok := ref.(*ssa.UnOp); !ok || load.Op != token.MUL {
					return false
				}
			}
		case *ssa.Call:
			b, ok := i.Call.Value.(*ssa.Builtin)
			if !ok || b.Name() != "len" && b.Name() != "cap" {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func lookupOnly(info *types.Info, id *ast.Ident, stack []ast.Node) bool {
	var expr ast.Expr = id
	for _, n := range slices.Backward(stack) {
		switch x := n.(type) {
		case *ast.ParenExpr:
			expr = x
		case *ast.SelectorExpr:
			if x.Sel != id {
				m := info.Selections[x]
				return x.X == expr && m != nil && m.Obj().Name() == "Lookup"
			}
			expr = x
		default:
			return false
		}
	}
	return false
}

// A private lookup table may be assembled once at initialisation. Only
// accept self-contained builders over constants and private literal slices.
// No callbacks, external stores or escaping references are allowed. Check
// the consumers of the result and of each input separately.
func (a *flowIndex) tableBuilder(info *types.Info, obj *types.Var, e ast.Expr) ([]*types.Var, bool) {
	call, ok := e.(*ast.CallExpr)
	if !ok || len(call.Args) != 0 {
		return nil, false
	}
	switch obj.Type().String() {
	case "map[string]struct{}", "[]*net.IPNet":
	default:
		return nil, false
	}
	var body *ast.BlockStmt
	switch f := call.Fun.(type) {
	case *ast.FuncLit:
		body = f.Body
	case *ast.Ident:
		fn := typeutil.StaticCallee(info, call)
		if fn == nil || fn.Pkg() != obj.Pkg() {
			return nil, false
		}
		fun := a.prog.FuncValue(fn)
		if fun == nil {
			return nil, false
		}
		d, ok := fun.Syntax().(*ast.FuncDecl)
		if !ok || d.Recv != nil {
			return nil, false
		}
		body = d.Body
	}
	if body == nil {
		return nil, false
	}
	var deps []*types.Var
	for n := range ast.Preorder(body) {
		switch x := n.(type) {
		case *ast.FuncLit, *ast.GoStmt, *ast.DeferStmt, *ast.SendStmt, *ast.StarExpr, *ast.UnaryExpr:
			// The only pointer syntax allowed here is the element type of a
			// slice. It cannot be used to access storage through a pointer.
			if star, ok := x.(*ast.StarExpr); ok && info.Types[star].IsType() {
				continue
			}
			return nil, false
		case *ast.Ident:
			v, ok := info.Uses[x].(*types.Var)
			if !ok || v.Pos() > body.Pos() && v.Pos() < body.End() {
				continue
			}
			if v.Pkg() != obj.Pkg() || v.Exported() || v.Type().String() != "[]string" || a.literals[v] == "" {
				return nil, false
			}
			deps = append(deps, v)
		case *ast.CallExpr:
			if id, ok := x.Fun.(*ast.Ident); ok {
				if b, ok := info.Uses[id].(*types.Builtin); ok && (b.Name() == "len" || b.Name() == "append" || b.Name() == "make") {
					continue
				}
			}
			f := typeutil.StaticCallee(info, x)
			if f == nil || f.FullName() != "net.ParseCIDR" {
				return nil, false
			}
		}
	}
	return deps, true
}
