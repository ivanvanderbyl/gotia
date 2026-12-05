//go:build go1.27

package explain

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
)

func GenerateCompanionProbeFile(pkgName string) []byte {
	src := fmt.Sprintf(`package %s

import (
	"cmp"
	"encoding/json/v2"
	"os"
	"sync"
)

var (
	__gotiaMu     sync.Mutex
	__gotiaCounts = map[string]int{}
)

func __gotiaInc(k string) {
	__gotiaMu.Lock()
	__gotiaCounts[k]++
	if out := os.Getenv("GOTIA_PROBE_OUT"); out != "" {
		if b, err := json.Marshal(__gotiaCounts, json.Deterministic(true)); err == nil {
			_ = os.WriteFile(out, b, 0o644)
		}
	}
	__gotiaMu.Unlock()
}

func __gotiaBool(v bool) bool {
	__gotiaInc("entered_line")
	if v {
		__gotiaInc("cond_true")
	} else {
		__gotiaInc("cond_false")
	}
	return v
}

func __gotiaSCAnd(lhs, rhs func() bool) bool {
	__gotiaInc("entered_line")
	if !lhs() {
		__gotiaInc("sc_rhs_skipped")
		__gotiaInc("cond_false")
		return false
	}
	__gotiaInc("sc_rhs_eval")
	r := rhs()
	if r {
		__gotiaInc("cond_true")
	} else {
		__gotiaInc("cond_false")
	}
	return r
}

func __gotiaSCOr(lhs, rhs func() bool) bool {
	__gotiaInc("entered_line")
	if lhs() {
		__gotiaInc("sc_rhs_skipped")
		__gotiaInc("cond_true")
		return true
	}
	__gotiaInc("sc_rhs_eval")
	r := rhs()
	if r {
		__gotiaInc("cond_true")
	} else {
		__gotiaInc("cond_false")
	}
	return r
}

func __gotiaRelCmp[T cmp.Ordered](a, b T, op string) bool {
	__gotiaInc("entered_line")
	switch {
	case a < b:
		__gotiaInc("rel_lt")
	case a == b:
		__gotiaInc("rel_eq")
	default:
		__gotiaInc("rel_gt")
	}
	var res bool
	switch op {
	case "<=":
		res = a <= b
	case "<":
		res = a < b
	case ">=":
		res = a >= b
	case ">":
		res = a > b
	case "==":
		res = a == b
	case "!=":
		res = a != b
	}
	if res {
		__gotiaInc("cond_true")
	} else {
		__gotiaInc("cond_false")
	}
	return res
}
`, pkgName)
	return []byte(src)
}

func GenerateLineMutants(filename string, src []byte, targetLine int) []MutantSpec {
	type opReplacement struct {
		to   token.Token
		desc string
	}
	table := map[token.Token][]opReplacement{
		token.LEQ:  {{token.LSS, "changing <= to <"}, {token.GTR, "changing <= to >"}},
		token.LSS:  {{token.LEQ, "changing < to <="}, {token.GEQ, "changing < to >="}},
		token.GEQ:  {{token.GTR, "changing >= to >"}, {token.LSS, "changing >= to <"}},
		token.GTR:  {{token.GEQ, "changing > to >="}, {token.LEQ, "changing > to <="}},
		token.EQL:  {{token.NEQ, "changing == to !="}},
		token.NEQ:  {{token.EQL, "changing != to =="}},
		token.LAND: {{token.LOR, "changing && to ||"}},
		token.LOR:  {{token.LAND, "changing || to &&"}},
	}

	fsetProbe := token.NewFileSet()
	fProbe, err := parser.ParseFile(fsetProbe, filename, src, parser.ParseComments)
	if err != nil {
		return nil
	}
	var origOp token.Token
	ast.Inspect(fProbe, func(n ast.Node) bool {
		if bin, ok := n.(*ast.BinaryExpr); ok && fsetProbe.Position(bin.OpPos).Line == targetLine {
			if _, ok := table[bin.Op]; ok && origOp == token.ILLEGAL {
				origOp = bin.Op
				return false
			}
		}
		return true
	})

	var specs []MutantSpec
	for _, repl := range table[origOp] {
		fset := token.NewFileSet()
		f, _ := parser.ParseFile(fset, filename, src, parser.ParseComments)
		mutated := false
		ast.Inspect(f, func(n ast.Node) bool {
			if bin, ok := n.(*ast.BinaryExpr); ok && !mutated && fset.Position(bin.OpPos).Line == targetLine && bin.Op == origOp {
				bin.Op = repl.to
				mutated = true
				return false
			}
			return true
		})
		if mutated {
			var buf bytes.Buffer
			if format.Node(&buf, fset, f) == nil {
				specs = append(specs, MutantSpec{Desc: repl.desc, MutatedSrc: buf.Bytes()})
			}
		}
	}
	return specs
}
