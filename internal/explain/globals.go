//go:build go1.27

package explain

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"

	"golang.org/x/tools/go/packages"
	"golang.org/x/tools/go/ssa"
)

// Index only package-private literal data whose uses can all be inspected
// in this package. An assignment, address escape, or unknown container
// consumer anywhere (including tests and init) revokes the summary.
func (a *flowIndex) indexGlobals(p *packages.Package) {
	info := p.TypesInfo
	for _, file := range p.Syntax {
		for _, decl := range file.Decls {
			d, ok := decl.(*ast.GenDecl)
			if !ok || d.Tok != token.VAR {
				continue
			}
			for _, spec := range d.Specs {
				vs := spec.(*ast.ValueSpec)
				if len(vs.Names) != len(vs.Values) {
					continue
				}
				for i, id := range vs.Names {
					obj, ok := info.Defs[id].(*types.Var)
					if !ok || obj.Exported() || !literalData(info, vs.Values[i], obj.Type()) {
						continue
					}
					a.literals[obj] = assertionKey(vs.Values[i], map[*ast.SelectorExpr]bool{})
				}
			}
		}
	}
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
			if ok && a.literals[obj] != "" && !a.readUse(info, obj, id, stack) {
				delete(a.literals, obj)
			}
			return true
		})
	}
}

func literalData(info *types.Info, e ast.Expr, t types.Type) bool {
	basic := func(t types.Type) bool {
		b, ok := types.Unalias(t).(*types.Basic)
		return ok && b.Kind() != types.UnsafePointer
	}
	if basic(t) {
		return info.Types[e].Value != nil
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

func (a *flowIndex) readUse(info *types.Info, obj *types.Var, id *ast.Ident, stack []ast.Node) bool {
	_, scalar := obj.Type().Underlying().(*types.Basic)
	var expr ast.Expr = id
	for _, parent := range slices.Backward(stack) {
		switch x := parent.(type) {
		case *ast.ParenExpr:
			expr = x
			continue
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
					return b.Name() == "len" || b.Name() == "cap"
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
					case "slices.Contains", "slices.ContainsFunc", "slices.Equal", "slices.Clone", "maps.Clone", "maps.Equal":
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
	for _, use := range *p.Referrers() {
		switch i := use.(type) {
		case *ssa.DebugRef, *ssa.Range, *ssa.Lookup, *ssa.Index:
		case *ssa.IndexAddr:
			for _, ref := range *i.Referrers() {
				if _, ok := ref.(*ssa.DebugRef); ok {
					continue
				}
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
