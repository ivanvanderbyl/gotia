//go:build go1.27

package explain

import (
	"go/token"
	"go/types"
	"math/bits"

	"golang.org/x/tools/go/ssa"
)

// A transfer summary describes the parameters contributing to one return
// slot in a straight-line function. It is reusable across test contexts.
// The normal slice evaluator still computes the fingerprint, so the same
// expression in a test helper and directly in a test can match.
type resultSlot struct {
	fn   *ssa.Function
	slot int
}
type transfer struct {
	inputs uint64
	ok     bool
}
type application struct {
	resultSlot
	arguments string
}

// Cache both supported and unsupported summaries. A provisional entry
// breaks recursion. Memory reads, branches, closure cells and dynamic
// calls all stay with the context-sensitive walker.
func (a *flowIndex) summary(key resultSlot, depth int) transfer {
	if depth > 160 {
		return transfer{}
	}
	if t, ok := a.transfers[key]; ok {
		return t
	}
	a.transfers[key] = transfer{}
	fn := key.fn
	if len(fn.Blocks) != 1 || len(fn.Params) > 64 || len(fn.FreeVars) != 0 {
		return transfer{}
	}
	instrs := fn.Blocks[0].Instrs
	ret, ok := instrs[len(instrs)-1].(*ssa.Return)
	if !ok || key.slot >= len(ret.Results) {
		return transfer{}
	}
	masks := map[ssa.Value]transfer{}
	for i, p := range fn.Params {
		masks[p] = transfer{1 << i, true}
	}
	var dependencies func(ssa.Value) transfer
	callee := func(call *ssa.Call, slot int) transfer {
		target := call.Call.StaticCallee()
		if target == nil {
			return transfer{}
		}
		t := a.summary(resultSlot{target, slot}, depth+1)
		if !t.ok {
			return transfer{}
		}
		var mask uint64
		for m := t.inputs; m != 0; m &= m - 1 {
			arg := dependencies(call.Call.Args[bits.TrailingZeros64(m)])
			if !arg.ok {
				return transfer{}
			}
			mask |= arg.inputs
		}
		return transfer{mask, true}
	}
	dependencies = func(v ssa.Value) transfer {
		if len(masks) > 12000 {
			return transfer{}
		}
		if b, ok := v.Type().Underlying().(*types.Basic); !ok || b.Kind() == types.UnsafePointer {
			return transfer{}
		}
		if mask, ok := masks[v]; ok {
			return mask
		}
		var t transfer
		switch x := v.(type) {
		case *ssa.Const:
			t.ok = true
		case *ssa.BinOp:
			l, r := dependencies(x.X), dependencies(x.Y)
			t = transfer{l.inputs | r.inputs, l.ok && r.ok}
		case *ssa.UnOp:
			if x.Op != token.MUL && x.Op != token.ARROW {
				t = dependencies(x.X)
			}
		case *ssa.ChangeType:
			t = dependencies(x.X)
		case *ssa.Convert:
			t = dependencies(x.X)
		case *ssa.Call:
			t = callee(x, 0)
		case *ssa.Extract:
			if c, ok := x.Tuple.(*ssa.Call); ok {
				t = callee(c, x.Index)
			}
		}
		masks[v] = t
		return t
	}
	t := dependencies(ret.Results[key.slot])
	a.transfers[key] = t
	return t
}

// Instantiated results are local to a single assertion slice. All source
// and limit annotations are therefore retained on a cache hit. Key by
// exact argument fingerprints rather than SSA names or call sites.
func (s *sliceFlow) apply(key resultSlot, f *frame) (string, bool) {
	t := s.summary(key, 0)
	if !t.ok {
		return "", false
	}
	args := make([]string, 0, bits.OnesCount64(t.inputs))
	for m := t.inputs; m != 0; m &= m - 1 {
		i := bits.TrailingZeros64(m)
		args = append(args, s.value(node{key.fn.Params[i], f}))
	}
	k := application{key, digest(args...)}
	if value, ok := s.applied[k]; ok {
		return value, true
	}
	if s.applied == nil {
		s.applied = map[application]string{}
	}
	value := s.returnKey(f, key.slot)
	s.applied[k] = value
	return value, true
}
