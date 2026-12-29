//go:build go1.27

package explain

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strings"
)

// Kinds of probe.
const (
	kindEntry      = "entry"
	kindArm        = "arm"
	kindCondition  = "condition"
	kindComparison = "comparison"
)

// Outcomes a probe can record. A probe's outcomes are numbered from its ID
// times outcomeSlots.
const (
	outcomeFalse   = 0 // also "reached" for entry and arm probes
	outcomeTrue    = 1
	outcomeLess    = 2
	outcomeEqual   = 3
	outcomeGreater = 4
	outcomeSlots   = 8
)

// probe is one observation point written into the function.
type probe struct {
	id   int
	kind string
	line int
	// decision is the index of the decision an arm belongs to, or the
	// decision a condition is part of, or -1.
	decision int
	// label names an arm, and expr is the source of a condition.
	label string
	expr  string
	// op, left and right describe a comparison.
	op, left, right string
	// loop reports a condition that controls a for loop.
	loop bool
	// level is how much of the probe is written: 2 in full, 1 a comparison
	// reduced to a condition, 0 nothing.
	level int
	// off is where the probe sits in the file. For an arm with a body, from
	// and to are the extent of the body.
	off, from, to int
}

// decision is a statement that chooses between arms.
type decision struct {
	kind   string // if, switch, type switch, select, for, range, func
	line   int
	source string
}

// instrumented is a function with its probes.
type instrumented struct {
	fset      *token.FileSet
	file      *ast.File
	src       []byte
	fn        *ast.FuncDecl
	first     int // first probe ID when instrumenting several files together
	probes    []*probe
	decisions []decision
	// edits by probe ID.
	edits map[int][]edit
}

type edit struct {
	start, end int
	text       string
	// closing edits at an offset go before opening ones, inner ones first.
	closing bool
	seq     int
}

// instrument parses src and plans the probes of the function declared
// around line.
func instrument(filename string, src []byte, line int) (*instrumented, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, src, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	for _, imp := range file.Imports {
		if imp.Path.Value == `"C"` {
			return nil, fmt.Errorf("%s uses cgo, which cannot be instrumented", filename)
		}
	}
	in := &instrumented{fset: fset, file: file, src: src, edits: map[int][]edit{}}
	for _, d := range file.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Body == nil {
			continue
		}
		if fset.Position(fd.Pos()).Line <= line && line <= fset.Position(fd.End()).Line {
			in.fn = fd
		}
	}
	if in.fn == nil {
		return nil, fmt.Errorf("%s:%d is not inside a function with a body", filename, line)
	}
	in.plan()
	return in, nil
}

func (in *instrumented) offset(p token.Pos) int { return in.fset.Position(p).Offset }
func (in *instrumented) lineOf(p token.Pos) int { return in.fset.Position(p).Line }

// text returns the source between two positions on one line, shortened.
func (in *instrumented) text(from, to token.Pos) string {
	s := string(in.src[in.offset(from):in.offset(to)])
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 160 {
		s = s[:157] + "..."
	}
	return s
}

func (in *instrumented) newProbe(p probe) *probe {
	p.id = in.first + len(in.probes)
	p.level = 2
	in.probes = append(in.probes, &p)
	return &p
}

func (in *instrumented) newDecision(kind string, at token.Pos, source string) int {
	in.decisions = append(in.decisions, decision{kind, in.lineOf(at), source})
	return len(in.decisions) - 1
}

func (in *instrumented) insert(id int, at token.Pos, text string, closing bool) {
	off := in.offset(at)
	in.edits[id] = append(in.edits[id], edit{off, off, text, closing, len(in.edits[id])})
}

// arm adds a probe at the start of a block or clause body.
func (in *instrumented) arm(dec int, after token.Pos, line int, label string, body ast.Node) {
	p := in.newProbe(probe{kind: kindArm, line: line, decision: dec, label: label,
		off: in.offset(after), from: in.offset(after), to: in.offset(body.End())})
	in.insert(p.id, after, fmt.Sprintf(" gotiaHit(%d);", p.id), false)
}

func (in *instrumented) plan() {
	fn := in.fn
	entry := in.newProbe(probe{kind: kindEntry, line: in.lineOf(fn.Pos()), decision: -1, label: "function called"})
	in.insert(entry.id, fn.Body.Lbrace+1, fmt.Sprintf(" gotiaHit(%d);", entry.id), false)

	done := map[ast.Expr]bool{}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncLit:
			dec := in.newDecision("func", n.Pos(), "func literal")
			in.arm(dec, n.Body.Lbrace+1, in.lineOf(n.Pos()), "called", n.Body)
		case *ast.IfStmt:
			dec := in.newDecision("if", n.Pos(), in.text(n.Pos(), n.Body.Lbrace))
			in.arm(dec, n.Body.Lbrace+1, in.lineOf(n.Body.Lbrace), "then", n.Body)
			switch els := n.Else.(type) {
			case *ast.BlockStmt:
				in.arm(dec, els.Lbrace+1, in.lineOf(els.Lbrace), "else", els)
			case nil:
				p := in.newProbe(probe{kind: kindArm, line: in.lineOf(n.Body.Rbrace), decision: dec, label: "condition false (no else)", off: in.offset(n.Body.Rbrace)})
				in.insert(p.id, n.Body.Rbrace+1, fmt.Sprintf(" else { gotiaHit(%d) }", p.id), true)
			}
			in.conditions(dec, n.Cond, false, done)
		case *ast.ForStmt:
			dec := in.newDecision("for", n.Pos(), in.text(n.Pos(), n.Body.Lbrace))
			in.arm(dec, n.Body.Lbrace+1, in.lineOf(n.Body.Lbrace), "loop body", n.Body)
			if n.Cond != nil {
				in.conditions(dec, n.Cond, true, done)
			}
		case *ast.RangeStmt:
			dec := in.newDecision("range", n.Pos(), in.text(n.Pos(), n.Body.Lbrace))
			in.arm(dec, n.Body.Lbrace+1, in.lineOf(n.Body.Lbrace), "loop body", n.Body)
		case *ast.SwitchStmt:
			dec := in.newDecision("switch", n.Pos(), in.text(n.Pos(), n.Body.Lbrace))
			in.clauses(dec, n.Body, true, func(c *ast.CaseClause) {
				if n.Tag != nil {
					return
				}
				for _, e := range c.List {
					in.conditions(dec, e, false, done)
				}
			})
		case *ast.TypeSwitchStmt:
			dec := in.newDecision("type switch", n.Pos(), in.text(n.Pos(), n.Body.Lbrace))
			in.clauses(dec, n.Body, true, nil)
		case *ast.SelectStmt:
			dec := in.newDecision("select", n.Pos(), "select")
			in.clauses(dec, n.Body, false, nil)
		case *ast.BinaryExpr:
			if (n.Op == token.LAND || n.Op == token.LOR) && !done[n] {
				dec := in.newDecision("expression", n.Pos(), in.text(n.Pos(), n.End()))
				in.conditions(dec, n, false, done)
			}
		}
		return true
	})
}

// clauses adds an arm per clause of a switch or select body, and for a
// switch without a default clause an arm for no case matching.
func (in *instrumented) clauses(dec int, body *ast.BlockStmt, addDefault bool, each func(*ast.CaseClause)) {
	hasDefault := false
	for _, s := range body.List {
		switch c := s.(type) {
		case *ast.CaseClause:
			label := "default"
			if c.List == nil {
				hasDefault = true
			} else {
				label = in.text(c.Pos(), c.Colon)
				if each != nil {
					each(c)
				}
			}
			in.arm(dec, c.Colon+1, in.lineOf(c.Pos()), label, c)
		case *ast.CommClause:
			label := "default"
			if c.Comm != nil {
				label = in.text(c.Pos(), c.Colon)
			}
			in.arm(dec, c.Colon+1, in.lineOf(c.Pos()), label, c)
		}
	}
	if addDefault && !hasDefault {
		p := in.newProbe(probe{kind: kindArm, line: in.lineOf(body.Rbrace), decision: dec, label: "no case matched (no default)", off: in.offset(body.Rbrace)})
		sep := ""
		if len(body.List) > 0 {
			sep = "; "
		}
		in.insert(p.id, body.Rbrace, fmt.Sprintf("%sdefault: gotiaHit(%d) ", sep, p.id), true)
	}
}

// conditions adds a probe for every operand of the && and || operators
// that make up e.
func (in *instrumented) conditions(dec int, e ast.Expr, loop bool, done map[ast.Expr]bool) {
	done[e] = true
	switch x := e.(type) {
	case *ast.ParenExpr:
		in.conditions(dec, x.X, loop, done)
		return
	case *ast.UnaryExpr:
		if x.Op == token.NOT {
			in.conditions(dec, x.X, loop, done)
			return
		}
	case *ast.BinaryExpr:
		if x.Op == token.LAND || x.Op == token.LOR {
			in.conditions(dec, x.X, loop, done)
			in.conditions(dec, x.Y, loop, done)
			return
		}
		fn := map[token.Token]string{token.LSS: "gotiaLT", token.LEQ: "gotiaLE", token.GTR: "gotiaGT", token.GEQ: "gotiaGE"}[x.Op]
		gap := in.src[in.offset(x.X.End()):in.offset(x.Y.Pos())]
		if fn != "" && !bytes.Contains(gap, []byte("/")) {
			p := in.newProbe(probe{kind: kindComparison, line: in.lineOf(x.Pos()), decision: dec, loop: loop, off: in.offset(x.Pos()),
				expr: in.text(x.Pos(), x.End()), op: x.Op.String(), left: in.text(x.X.Pos(), x.X.End()), right: in.text(x.Y.Pos(), x.Y.End())})
			// The operator becomes a comma. Line breaks around it are kept,
			// so every line keeps its number.
			in.insert(p.id, x.X.Pos(), fmt.Sprintf("(%s(%d, ", fn, p.id), false)
			in.edits[p.id] = append(in.edits[p.id], edit{in.offset(x.X.End()), in.offset(x.Y.Pos()),
				"," + strings.Repeat("\n", bytes.Count(gap, []byte("\n"))) + " ", false, 1})
			in.insert(p.id, x.Y.End(), ") == gotiaTrue)", true)
			return
		}
	}
	p := in.newProbe(probe{kind: kindCondition, line: in.lineOf(e.Pos()), decision: dec, loop: loop, off: in.offset(e.Pos()), expr: in.text(e.Pos(), e.End())})
	open, shut := in.wrap(p.id, e)
	in.insert(p.id, e.Pos(), open, false)
	in.insert(p.id, e.End(), shut, true)
}

// wrap returns the text to put around a condition so that it is recorded
// and keeps its type. gotiaCond returns the type it is given, which is right
// for a value of a boolean type. A comparison is an untyped boolean, which a
// function cannot return, so its probe is compared with a constant to make
// it one again.
func (in *instrumented) wrap(id int, e ast.Expr) (open, shut string) {
	if b, ok := e.(*ast.BinaryExpr); ok {
		switch b.Op {
		case token.EQL, token.NEQ, token.LSS, token.LEQ, token.GTR, token.GEQ:
			return fmt.Sprintf("(gotiaCond(%d, ", id), ") == gotiaTrue)"
		}
	}
	return fmt.Sprintf("gotiaCond(%d, ", id), ")"
}

// source returns the file with the probes written in. Every line keeps its
// number.
func (in *instrumented) source() []byte {
	var edits []edit
	for _, p := range in.probes {
		switch {
		case p.level == 2:
			for _, e := range in.edits[p.id] {
				e.seq += p.id << 8
				edits = append(edits, e)
			}
		case p.level == 1 && p.kind == kindComparison:
			// A comparison the compiler would not take as one.
			es := in.edits[p.id]
			edits = append(edits,
				edit{es[0].start, es[0].start, fmt.Sprintf("(gotiaCond(%d, ", p.id), false, p.id << 8},
				edit{es[2].start, es[2].start, ") == gotiaTrue)", true, p.id << 8})
		}
	}
	slices.SortStableFunc(edits, func(a, b edit) int {
		if a.start != b.start {
			return a.start - b.start
		}
		if a.closing != b.closing {
			if a.closing {
				return -1
			}
			return 1
		}
		if a.closing {
			return b.seq - a.seq
		}
		return a.seq - b.seq
	})
	var out bytes.Buffer
	at := 0
	for _, e := range edits {
		if e.start < at {
			continue // overlapping edit: keep the outer one
		}
		out.Write(in.src[at:e.start])
		out.WriteString(e.text)
		at = e.end
	}
	out.Write(in.src[at:])
	return out.Bytes()
}

// lower writes less of the probes on the given lines, after the compiler
// rejected them there. It reports whether anything changed.
func (in *instrumented) lower(lines map[int]bool) bool {
	changed := false
	for _, p := range in.probes {
		if !lines[p.line] || p.level == 0 || p.kind == kindEntry || p.kind == kindArm {
			continue
		}
		if p.kind == kindComparison && p.level == 2 {
			p.level = 1
		} else {
			p.level = 0
		}
		changed = true
	}
	return changed
}

// support returns the source of the file that holds the probe functions.
func (in *instrumented) support(pkgName string) []byte {
	return fmt.Appendf(nil, supportSource, pkgName, "", len(in.probes)*outcomeSlots)
}

const supportSource = `// Code generated by gotia explain. DO NOT EDIT.

package %s

import (
%s	gotiaCmp "cmp"
	gotiaOS "os"
	gotiaStrconv "strconv"
	gotiaSync "sync"
	gotiaAtomic "sync/atomic"
)

const gotiaTrue = true

var (
	gotiaSeen                [%d]gotiaAtomic.Bool
	gotiaMu                  gotiaSync.Mutex
	gotiaOut                 *gotiaOS.File
	gotiaMutID, gotiaMutMode = gotiaMutation()
)

func gotiaMutation() (int, byte) {
	s := gotiaOS.Getenv("GOTIA_MUTATE")
	if len(s) < 2 {
		return -1, 0
	}
	id, err := gotiaStrconv.Atoi(s[1:])
	if err != nil {
		return -1, 0
	}
	return id, s[0]
}

func gotiaRecord(k int) {
	if gotiaMutID >= 0 && k/8 != gotiaMutID || gotiaSeen[k].Load() {
		return
	}
	gotiaMu.Lock()
	defer gotiaMu.Unlock()
	if gotiaSeen[k].Swap(true) {
		return
	}
	if gotiaOut == nil {
		path := gotiaOS.Getenv("GOTIA_PROBE_OUT")
		if gotiaMutID >= 0 {
			path = gotiaOS.Getenv("GOTIA_MUTATION_OUT")
		}
		if path == "" {
			return
		}
		f, err := gotiaOS.OpenFile(path, gotiaOS.O_APPEND|gotiaOS.O_CREATE|gotiaOS.O_WRONLY, 0o644)
		if err != nil {
			return
		}
		gotiaOut = f
	}
	gotiaOut.WriteString(gotiaStrconv.Itoa(k) + "\n")
}

func gotiaHit(id int) { gotiaRecord(id * 8) }

func gotiaCond[T ~bool](id int, v T) T {
	if v {
		gotiaRecord(id*8 + 1)
	} else {
		gotiaRecord(id * 8)
	}
	if gotiaMutID == id {
		return !v
	}
	return v
}

func gotiaLT[T gotiaCmp.Ordered](id int, a, b T) bool {
	return gotiaOrd(id, a < b, a <= b, a < b, a == b, a > b)
}

func gotiaLE[T gotiaCmp.Ordered](id int, a, b T) bool {
	return gotiaOrd(id, a <= b, a < b, a < b, a == b, a > b)
}

func gotiaGT[T gotiaCmp.Ordered](id int, a, b T) bool {
	return gotiaOrd(id, a > b, a >= b, a < b, a == b, a > b)
}

func gotiaGE[T gotiaCmp.Ordered](id int, a, b T) bool {
	return gotiaOrd(id, a >= b, a > b, a < b, a == b, a > b)
}

func gotiaOrd(id int, v, boundary, lt, eq, gt bool) bool {
	if v {
		gotiaRecord(id*8 + 1)
	} else {
		gotiaRecord(id * 8)
	}
	switch {
	case lt:
		gotiaRecord(id*8 + 2)
	case eq:
		gotiaRecord(id*8 + 3)
	case gt:
		gotiaRecord(id*8 + 4)
	}
	if gotiaMutID == id {
		if gotiaMutMode == 'b' {
			return boundary
		}
		return !v
	}
	return v
}
`
