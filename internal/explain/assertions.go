//go:build go1.27

package explain

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/format"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"golang.org/x/tools/go/ssa"
)

// SSA fingerprints the check. Syntax is needed only to locate probes,
// including inputs behind a local alias, slice or type assertion.
func tableReads(fields map[ast.Expr]bool, expr ast.Expr) {
	var visit func(ast.Node) bool
	visit = func(n ast.Node) bool {
		e, ok := n.(ast.Expr)
		if !ok {
			return true
		}
		if fields[e] {
			return false
		}
		switch x := e.(type) {
		case *ast.FuncLit:
			return false
		case *ast.Ident:
			if v := definition(x); v != nil {
				ast.Inspect(v, visit)
			}
		}
		fields[e] = true
		return true
	}
	ast.Inspect(expr, visit)
}

func syntaxKey(e ast.Expr) string {
	var b bytes.Buffer
	_ = format.Node(&b, token.NewFileSet(), e)
	return digest(b.String())
}

func rangeVariable(id *ast.Ident) bool {
	if id.Obj == nil {
		return false
	}
	decl, ok := id.Obj.Decl.(*ast.AssignStmt)
	if !ok || len(decl.Rhs) != 1 {
		return false
	}
	op, ok := decl.Rhs[0].(*ast.UnaryExpr)
	return ok && op.Op == token.RANGE
}

// Only follow initialisers preceding the use. Range bindings have a
// synthetic declaration in go/parser and are handled at their selectors.
func definition(id *ast.Ident) ast.Expr {
	if id.Obj == nil || rangeVariable(id) {
		return nil
	}
	var rhs []ast.Expr
	slot, count := -1, 0
	switch def := id.Obj.Decl.(type) {
	case *ast.AssignStmt:
		rhs, count = def.Rhs, len(def.Lhs)
		for i, x := range def.Lhs {
			if v, ok := x.(*ast.Ident); ok && v.Obj == id.Obj {
				slot = i
			}
		}
	case *ast.ValueSpec:
		rhs, count = def.Values, len(def.Names)
		for i, v := range def.Names {
			if v.Obj == id.Obj {
				slot = i
			}
		}
	}
	if slot < 0 || len(rhs) == 0 {
		return nil
	}
	if len(rhs) == 1 && count > 1 && rhs[0].End() < id.Pos() {
		return rhs[0]
	}
	if slot < len(rhs) && rhs[slot].End() < id.Pos() {
		return rhs[slot]
	}
	return nil
}

func failureBlock(info *types.Info, b *ast.BlockStmt) bool {
	for _, stmt := range b.List {
		e, ok := stmt.(*ast.ExprStmt)
		if !ok {
			continue
		}
		call, ok := e.X.(*ast.CallExpr)
		if !ok {
			continue
		}
		s, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			continue
		}
		switch s.Sel.Name {
		case "Fatal", "Fatalf", "Error", "Errorf", "Fail", "FailNow":
			if method, ok := info.ObjectOf(s.Sel).(*types.Func); ok && method.Pkg() != nil && method.Pkg().Path() == "testing" {
				return true
			}
		}
	}
	return false
}

// Locate conventional checks. Record a hit only if the check was reached,
// rather than assigning every assertion in a table to every row.
func (in *instrumented) checks(a *flowIndex) {
	info := a.info[in.file]
	fields := map[ast.Expr]bool{}
	subtests := map[*ast.RangeStmt][]*ast.BlockStmt{}
	names := map[ast.Node]bool{}
	marker := func(e ast.Expr, stack []ast.Node) *probe {
		tableReads(fields, e)
		p := in.newProbe(probe{kind: "assert", line: in.lineOf(e.Pos())})
		var fn *ssa.Function
		for _, node := range stack {
			if owner := a.owners[node]; owner != nil {
				fn = owner
			}
		}
		a.sites[p.id] = sink{fn, e}
		return p
	}
	ast.PreorderStack(in.file, nil, func(n ast.Node, stack []ast.Node) bool {
		if names[n] {
			return false
		}
		switch x := n.(type) {
		case *ast.CallExpr:
			// Record roots from actual testing calls only. A user method
			// named TempDir may return a meaningful, fixed input.
			if call, ok := a.refs[x].(*ssa.Call); ok {
				fn := call.Common().StaticCallee()
				if fn != nil && fn.Name() == "TempDir" && fn.Pkg != nil && fn.Pkg.Pkg.Path() == "testing" {
					p := in.newProbe(probe{kind: "tempdir", line: in.lineOf(x.Pos())})
					in.insert(p.id, x.Pos(), "gotiaTempDir(", false)
					in.insert(p.id, x.End(), ")", true)
				}
			}
			// Table columns passed to helpers can reach a check in another file.
			if sel, ok := x.Fun.(*ast.SelectorExpr); ok {
				switch sel.Sel.Name {
				case "Run":
					if len(x.Args) == 2 {
						if fn, ok := x.Args[1].(*ast.FuncLit); ok {
							names[x.Args[0]] = true
							in.repetition(a, x, fn, stack)
							for _, ancestor := range stack {
								if loop, ok := ancestor.(*ast.RangeStmt); ok {
									subtests[loop] = append(subtests[loop], fn.Body)
								}
							}
						}
					}
					return true
				case "Log", "Logf", "Error", "Errorf", "Fatal", "Fatalf", "Skip", "Skipf":
					return true
				}
			}
			for _, arg := range x.Args {
				if _, ok := arg.(*ast.FuncLit); !ok {
					tableReads(fields, arg)
				}
			}
		case *ast.RangeStmt:
			// The collection used to drive an inner loop is an input of the
			// enclosing row. Preserve its contents even when the loop is empty.
			if _, ok := x.X.(*ast.SelectorExpr); ok {
				tableReads(fields, x.X)
			}
		case *ast.AssignStmt:
			// Follow declarations at their uses. An alias used solely as
			// a subtest name must not become a table input.
			if x.Tok == token.DEFINE {
				return true
			}
			for _, rhs := range x.Rhs {
				switch rhs.(type) {
				case *ast.Ident, *ast.SelectorExpr:
					tableReads(fields, rhs)
				}
			}
		case *ast.SwitchStmt:
			if x.Tag != nil {
				tableReads(fields, x.Tag)
			}
		case *ast.IfStmt:
			// A row may select the assertion via a guard and early return.
			tableReads(fields, x.Cond)
			if failureBlock(info, x.Body) {
				p := marker(x.Cond, stack)
				p.expr = operation(info, x.Cond)
				in.insert(p.id, x.Cond.Pos(), fmt.Sprintf("gotiaCheck(%d, ", p.id), false)
				in.insert(p.id, x.Cond.End(), ")", true)
			}
		case *ast.BlockStmt:
			for _, stmt := range x.List {
				in.observeStatement(a, stmt)
				e, ok := stmt.(*ast.ExprStmt)
				if !ok {
					continue
				}
				call, ok := e.X.(*ast.CallExpr)
				if !ok {
					continue
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					continue
				}
				var recv bytes.Buffer
				_ = format.Node(&recv, in.fset, sel.X)
				name := recv.String()
				if name != "assert" && name != "require" && !strings.HasSuffix(name, ".Require()") && !strings.HasSuffix(name, ".Assert()") && !suiteCheck(stack, name, sel.Sel.Name) {
					continue
				}
				p := marker(call, stack)
				in.insert(p.id, call.Pos(), fmt.Sprintf("gotiaAssert(%d,3); ", p.id), false)
			}
		}
		return true
	})

	// Group reads by dynamic iteration. Two loops can exercise identical
	// columns while pairing inputs with different expected values.
	rows := map[*ast.RangeStmt]string{}
	ast.PreorderStack(in.file, nil, func(n ast.Node, stack []ast.Node) bool {
		var id *ast.Ident
		var read ast.Expr
		var label string
		switch x := n.(type) {
		case *ast.SelectorExpr:
			if a.methods[x] {
				return true
			}
			id, _ = x.X.(*ast.Ident)
			read, label = x, x.Sel.Name
		case *ast.Ident:
			if !fields[x] {
				return true
			}
			// A struct column is captured separately. A method, however,
			// consumes the receiver itself, not the bound function value.
			if sel, ok := stack[len(stack)-1].(*ast.SelectorExpr); ok && !a.methods[sel] {
				return true
			}
			id, read = x, x
		default:
			return true
		}
		if id == nil || info.Uses[id] == nil {
			return true
		}
		// Assignment-form ranges reuse a variable outside the loop. Bind
		// each read to the innermost range that assigns that same object.
		matches := func(e ast.Expr) bool {
			v, ok := e.(*ast.Ident)
			return ok && info.ObjectOf(v) == info.Uses[id]
		}
		var loop *ast.RangeStmt
		for _, ancestor := range slices.Backward(stack) {
			if l, ok := ancestor.(*ast.RangeStmt); ok && id.Pos() > l.Body.Lbrace && (matches(l.Key) || matches(l.Value)) {
				loop = l
				break
			}
		}
		if loop == nil {
			return true
		}
		if read == id {
			// Avoid instrumenting arbitrary counters in tight setup loops.
			if len(subtests[loop]) == 0 && !a.tables[loop] {
				return true
			}
			label = "$value"
			if matches(loop.Key) {
				label = "$key"
			}
		} else if !fields[read] {
			// A row shortcut is valid only after installing a value probe.
			if v := a.refs[read]; v != nil {
				if _, ok := a.rows[v]; !ok {
					a.rows[v] = rowInput{label, -1}
				}
			}
			return true
		}
		// Wrap an addressable receiver via its original pointer. Passing
		// a copy to a pointer method would silently discard its writes.
		addressable := false
		switch parent := stack[len(stack)-1].(type) {
		case *ast.SelectorExpr:
			addressable = true
		case *ast.UnaryExpr:
			if parent.Op == token.AND {
				read = parent
			}
		case *ast.AssignStmt:
			if read.Pos() < parent.TokPos {
				return true
			}
		case *ast.RangeStmt:
			if read != parent.X {
				return true
			}
		case *ast.IncDecStmt:
			return true
		case *ast.IndexExpr, *ast.SliceExpr, *ast.ParenExpr:
			addressable = true
		}
		p := in.newProbe(probe{kind: "field", line: in.lineOf(read.Pos()), expr: label})
		if value := a.refs[read]; value != nil {
			a.rows[value] = rowInput{label, p.id}
		}
		row := rows[loop]
		if row == "" {
			row = fmt.Sprintf("gotiaIteration%d", p.id)
			rows[loop] = row
			// A filtered test still evaluates every subtest name and setup.
			// Bind precomputed values only to the iterations actually selected.
			for _, body := range subtests[loop] {
				in.insert(p.id, body.Lbrace+1, fmt.Sprintf(" gotiaSelectRow(%d,%s); ", p.id, row), false)
			}
			in.insert(p.id, loop.Body.Lbrace+1, fmt.Sprintf(" %s:=gotiaNextRow(%d); ", row, p.id), false)
		}
		open, close := fmt.Sprintf("gotiaField(%d, %s, ", p.id, row), ")"
		if addressable {
			open, close = "(*"+open+"&", "))"
		}
		in.insert(p.id, read.Pos(), open, false)
		in.insert(p.id, read.End(), close, true)
		return true
	})
}

// Testify suites promote assertion methods to the test method receiver.
func suiteCheck(stack []ast.Node, recv, method string) bool {
	switch strings.TrimSuffix(method, "f") {
	case "Equal", "NotEqual", "EqualValues", "Error", "ErrorIs", "NoError", "Nil", "NotNil", "True", "False", "Contains", "NotContains", "Len", "Empty", "NotEmpty", "Zero", "NotZero", "Greater", "Less", "ElementsMatch":
	default:
		return false
	}
	for _, n := range stack {
		if fn, ok := n.(*ast.FuncDecl); ok && fn.Recv != nil && strings.HasPrefix(fn.Name.Name, "Test") {
			names := fn.Recv.List[0].Names
			return len(names) == 1 && names[0].Name == recv
		}
	}
	return false
}

// Record bounded table inputs and expected values without evaluating the
// expression twice or calling user-defined String methods.
const fieldImports = `    gotiaRuntime "runtime"
    gotiaPath "path/filepath"
    gotiaFmt "fmt"
    gotiaHash "crypto/sha256"
    gotiaReflect "reflect"
    gotiaSort "sort"
`

const fieldSource = `
func gotiaCheck[T ~bool](id int, v T) T { gotiaAssert(id,4); return v }

var gotiaContexts = map[string]bool{}

func gotiaAssert(id, skip int) {
    if gotiaOS.Getenv("GOTIA_PROBE_OUT")==""{return}
    gotiaHit(id)
    var pcs [32]uintptr
    count:=gotiaRuntime.Callers(skip,pcs[:])
    frames:=gotiaRuntime.CallersFrames(pcs[:count])
    key:="a"+gotiaStrconv.Itoa(id)
    for {
        frame,more:=frames.Next()
        if frame.Function=="testing.tRunner" || frame.File==""{break}
        key+=gotiaFmt.Sprintf(":%x",gotiaPath.Base(frame.File)+":"+gotiaStrconv.Itoa(frame.Line))
        if !more{break}
    }
    gotiaMu.Lock()
    defer gotiaMu.Unlock()
    if gotiaOut!=nil && !gotiaContexts[key]{gotiaContexts[key]=true;gotiaOut.WriteString(key+"\n")}
}

// Register the exact returned roots and their symlink-resolved names.
// Ordinals distinguish two directories created during the same run.
// Nothing changes the paths passed to the application.
var gotiaRoots [][2]string
func gotiaTempDir(dir string) string {
    if gotiaOS.Getenv("GOTIA_PROBE_OUT")==""{return dir}
    canonical,_:=gotiaPath.EvalSymlinks(dir)
    gotiaMu.Lock()
    gotiaRoots=append(gotiaRoots,[2]string{dir,canonical})
    gotiaMu.Unlock()
    return dir
}

func gotiaRelative(value string)(int,string){
    gotiaMu.Lock()
    defer gotiaMu.Unlock()
    for i:=len(gotiaRoots)-1;i>=0;i--{
        for _,root:=range gotiaRoots[i]{
            if len(root)==0 || len(value)<len(root) || value[:len(root)]!=root{continue}
            if len(value)==len(root)||gotiaOS.IsPathSeparator(value[len(root)]){return i+1,value[len(root):]}
        }
    }
    return 0,value
}

var gotiaRowCounter gotiaAtomic.Uint64

func gotiaNextRow(scope int) string {
    return gotiaStrconv.Itoa(scope)+"."+gotiaStrconv.FormatUint(gotiaRowCounter.Add(1),10)
}

func gotiaSelectRow(id int, row string) {
    if gotiaOS.Getenv("GOTIA_PROBE_OUT")==""{return}
    gotiaHit(id)
    gotiaMu.Lock()
    defer gotiaMu.Unlock()
    if gotiaOut!=nil{gotiaOut.WriteString("r"+row+"\n")}
}

var gotiaReadCount gotiaAtomic.Uint64
func gotiaField[T any](id int, row string, value T) T {
    if gotiaOS.Getenv("GOTIA_PROBE_OUT")==""{return value}
    gotiaHit(id)
    reads:=gotiaReadCount.Add(1)
    if reads>8192 {
        gotiaRecord(id*8+1)
        return value
    }
    remaining:=4096
    digest:=gotiaDigest(gotiaReflect.ValueOf(value),16,&remaining)
    if digest==""{digest="unknown"}
    gotiaMu.Lock()
    defer gotiaMu.Unlock()
    if gotiaOut!=nil{gotiaOut.WriteString("v"+gotiaStrconv.Itoa(id)+":"+row+"="+digest+"\n")}
    return value
}

// A fixed-size digest per child keeps nested values bounded. Avoid
// Interface, Stringer and MarshalJSON, which may execute application code.
func gotiaDigest(v gotiaReflect.Value, depth int, remaining *int) string {
    if depth==0 || *remaining<=0{return ""}
    *remaining--
    if !v.IsValid(){return "nil"}
    h:=gotiaHash.New()
    gotiaFmt.Fprintf(h,"%q:",v.Type().String())
    child:=func(x gotiaReflect.Value) string{return gotiaDigest(x,depth-1,remaining)}
    switch v.Kind(){
    case gotiaReflect.Bool:gotiaFmt.Fprint(h,v.Bool())
    case gotiaReflect.Int,gotiaReflect.Int8,gotiaReflect.Int16,gotiaReflect.Int32,gotiaReflect.Int64:gotiaFmt.Fprint(h,v.Int())
    case gotiaReflect.Uint,gotiaReflect.Uint8,gotiaReflect.Uint16,gotiaReflect.Uint32,gotiaReflect.Uint64,gotiaReflect.Uintptr:gotiaFmt.Fprint(h,v.Uint())
    case gotiaReflect.Float32,gotiaReflect.Float64:gotiaFmt.Fprint(h,v.Float())
    case gotiaReflect.Complex64,gotiaReflect.Complex128:gotiaFmt.Fprint(h,v.Complex())
    case gotiaReflect.String:
        if v.Len()>65536{return ""}
        if id,tail:=gotiaRelative(v.String());id!=0{
            h.Reset()
            gotiaFmt.Fprintf(h,"tempdir/%q/%d:%s",v.Type().String(),id,tail)
        }else{gotiaFmt.Fprint(h,v.String())}
    case gotiaReflect.Interface,gotiaReflect.Pointer:
        if !v.IsNil(){
            d:=child(v.Elem())
            if d==""{return ""}
            gotiaFmt.Fprint(h,d)
        }
    case gotiaReflect.Map:
        if v.IsNil(){gotiaFmt.Fprint(h,"nil");break}
        var pairs []string
        it:=v.MapRange()
        for it.Next(){
            key,val:=child(it.Key()),child(it.Value())
            if key==""||val==""{return ""}
            pairs=append(pairs,key+"="+val)
        }
        gotiaSort.Strings(pairs)
        for _,pair:=range pairs{gotiaFmt.Fprintln(h,pair)}
    case gotiaReflect.Struct,gotiaReflect.Slice,gotiaReflect.Array:
        if v.Kind()==gotiaReflect.Slice{
            if v.IsNil(){gotiaFmt.Fprint(h,"nil");break}
            gotiaFmt.Fprintf(h,"cap=%d:",v.Cap())
        }
        var n int
        var at func(int) gotiaReflect.Value
        if v.Kind()==gotiaReflect.Struct{n,at=v.NumField(),v.Field}else{n,at=v.Len(),v.Index}
        for i:=0;i<n;i++{
            d:=child(at(i))
            if d==""{return ""}
            gotiaFmt.Fprintln(h,d)
        }
    default:return ""
    }
    return gotiaFmt.Sprintf("%x",h.Sum(nil)[:12])
}
`
