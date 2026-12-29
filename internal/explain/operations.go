//go:build go1.27

package explain

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"strconv"
	"strings"

	"golang.org/x/tools/go/types/typeutil"
)

// A reached test statement can distinguish scenarios even when a callee
// is opaque. These facts are only used to rule out single-case coverage.
// Exclude labels, local variable names, test locations and nested bodies.
func (in *instrumented) observeStatement(a *flowIndex, stmt ast.Stmt) {
	pos := stmt.Pos()
	switch x := stmt.(type) {
	case *ast.AssignStmt, *ast.ReturnStmt:
	case *ast.IfStmt:
		// The initializer always runs, even when the branch is skipped.
		// Never fingerprint either arm before we know it was reached.
		if x.Init == nil {
			return
		}
		stmt = x.Init
	case *ast.ExprStmt:
		call, ok := x.X.(*ast.CallExpr)
		if !ok {
			return
		}
		if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
			switch sel.Sel.Name {
			case "Run", "Log", "Logf", "Fatal", "Fatalf", "Error", "Errorf", "Skip", "Skipf":
				return
			}
		}
	default:
		return
	}
	if key := operation(a.info[in.file], stmt); key != "" {
		p := in.newProbe(probe{kind: "operation", expr: key, line: in.lineOf(stmt.Pos())})
		in.insert(p.id, pos, " gotiaHit("+strconv.Itoa(p.id)+"); ", false)
	}
}

func operation(info *types.Info, root ast.Node) string {
	var parts []string
	label := ""
	var ignore map[ast.Node]bool
	ast.Inspect(root, func(n ast.Node) bool {
		if ignore[n] {
			return false
		}
		switch x := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.Ident:
			switch o := info.Uses[x].(type) {
			case *types.Func:
				if o.Pkg() != nil && o.Pkg().Path() != "testing" {
					parts = append(parts, o.FullName())
					if label == "" {
						label = o.FullName()
					}
				}
			case *types.Var:
				if o.IsField() || o.Pkg() != nil && o.Parent() == o.Pkg().Scope() {
					parts = append(parts, o.Name(), o.Type().String())
					if label == "" {
						label = o.Name()
					}
				}
			}
		case *ast.CompositeLit:
			if t := info.TypeOf(x); t != nil {
				parts = append(parts, "literal", t.String())
				if label == "" {
					label = "literal"
				}
			}
		case *ast.CallExpr:
			// Follow constant arguments through local initialisers. The
			// operation is still identified by its typed callee, not a local name.
			args := x.Args
			fn := typeutil.StaticCallee(info, x)
			if fn != nil && fn.Pkg() != nil && fn.Pkg().Path() == "testing" {
				return false
			}
			if fn != nil && fn.Pkg() != nil && strings.HasPrefix(fn.Pkg().Path(), "github.com/stretchr/testify/") && fn.Signature().Variadic() {
				// Do not turn optional diagnostic text into a difference.
				fixed := fn.Signature().Params().Len() - 1
				if fixed < len(args) {
					if ignore == nil {
						ignore = map[ast.Node]bool{}
					}
					for _, arg := range args[fixed:] {
						ignore[arg] = true
					}
					args = args[:fixed]
				}
			}
			for _, arg := range args {
				if id, ok := arg.(*ast.Ident); ok {
					if def := definition(id); def != nil {
						if c := info.Types[def]; c.Value != nil {
							parts = append(parts, c.Type.String(), c.Value.ExactString())
						}
					}
				}
			}
		case *ast.BinaryExpr:
			parts = append(parts, x.Op.String())
		}
		if expr, ok := n.(ast.Expr); ok {
			if c := info.Types[expr]; c.Value != nil {
				parts = append(parts, c.Type.String(), c.Value.ExactString())
				return false
			}
		}
		return true
	})
	if label == "" {
		return ""
	}
	return label + " " + digest(parts...)
}

// A single counted t.Run site with an index used only by the label is
// a repetition, not independent table inputs. Require an actual write to
// package state in the body and matching peer executions before reporting it.
func (in *instrumented) repetition(a *flowIndex, call *ast.CallExpr, fn *ast.FuncLit, stack []ast.Node) {
	if len(stack) < 3 {
		return
	}
	loop, ok := stack[len(stack)-3].(*ast.RangeStmt)
	if !ok || len(loop.Body.List) != 1 || loop.Value != nil || loop.Body.List[0] != stack[len(stack)-1] {
		return
	}
	info := a.info[in.file]
	run := typeutil.StaticCallee(info, call)
	if run == nil || run.Pkg() == nil || run.Pkg().Path() != "testing" {
		return
	}
	n := info.Types[loop.X].Value
	if n == nil || n.Kind() != constant.Int {
		return
	}
	count, ok := constant.Int64Val(n)
	if !ok || count < 2 || int64(int(count)) != count {
		return
	}
	if loop.Key != nil {
		key, ok := loop.Key.(*ast.Ident)
		if !ok || loop.Tok != token.DEFINE {
			return
		}
		for node := range ast.Preorder(fn.Body) {
			if id, ok := node.(*ast.Ident); ok && info.Defs[key] != nil && info.Uses[id] == info.Defs[key] {
				return
			}
		}
	}
	for _, stmt := range fn.Body.List {
		set, ok := stmt.(*ast.AssignStmt)
		if !ok {
			continue
		}
		for _, dst := range set.Lhs {
			var id *ast.Ident
			switch x := dst.(type) {
			case *ast.Ident:
				id = x
			case *ast.SelectorExpr:
				id = x.Sel
			default:
				continue
			}
			v, ok := info.Uses[id].(*types.Var)
			if !ok || v.Pkg() == nil || v.Parent() != v.Pkg().Scope() {
				continue
			}
			p := in.newProbe(probe{kind: "repeat", line: in.lineOf(set.Pos()), label: v.Pkg().Path() + "." + v.Name(), decision: int(count)})
			in.insert(p.id, set.End(), "; gotiaHit("+strconv.Itoa(p.id)+")", true)
			return
		}
	}
}
