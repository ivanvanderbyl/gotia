//go:build go1.27

package explain

import (
	"go/token"
	"slices"

	"golang.org/x/tools/go/ssa"
)

// A captured variable is an addressable cell. A single initializer
// is sufficient only when all accesses, including those inside closures,
// are reads and the initializer dominates each use or closure creation.
func capturedDefinition(load *ssa.UnOp, f *frame) node {
	cell := node{load.X, f}.resolve()
	a, ok := cell.v.(*ssa.Alloc)
	if !ok {
		return node{}
	}
	var store *ssa.Store
	for _, use := range *a.Referrers() {
		if i, ok := use.(*ssa.Store); ok {
			if i.Addr != a || store != nil {
				return node{}
			}
			store = i
		}
	}
	if store == nil {
		return node{}
	}
	var check func(ssa.Value, int) bool
	check = func(v ssa.Value, depth int) bool {
		if depth > 32 {
			return false
		}
		for _, use := range *v.Referrers() {
			if _, ok := use.(*ssa.DebugRef); ok || use == store {
				continue
			}
			if depth == 0 && !dominatesInstruction(store, use) {
				return false
			}
			switch i := use.(type) {
			case *ssa.UnOp:
				if i.Op != token.MUL {
					return false
				}
			case *ssa.MakeClosure:
				for j, b := range i.Bindings {
					if b == v && !check(i.Fn.(*ssa.Function).FreeVars[j], depth+1) {
						return false
					}
				}
			default:
				return false
			}
		}
		return true
	}
	if !check(a, 0) {
		return node{}
	}
	return node{store.Val, cell.f}
}

// Require a single result, a fresh receiver and an unambiguous field
// assignment. A second store or a pointer escape invalidates the binding.
func callbackField(site *ssa.Call, arg ssa.Value) *ssa.FieldAddr {
	ctor := site.Call.StaticCallee()
	if ctor == nil || len(ctor.Blocks) != 1 {
		return nil
	}
	block := ctor.Blocks[0].Instrs
	ret, ok := block[len(block)-1].(*ssa.Return)
	if !ok || len(ret.Results) != 1 {
		return nil
	}
	obj, ok := ret.Results[0].(*ssa.Alloc)
	if !ok {
		return nil
	}
	i := slices.Index(site.Call.Args, arg)
	if i < 0 || i >= len(ctor.Params) || slices.Contains(site.Call.Args[i+1:], arg) {
		return nil
	}
	param := ctor.Params[i]
	var field *ssa.FieldAddr
	for _, ref := range *param.Referrers() {
		if _, ok := ref.(*ssa.DebugRef); ok {
			continue
		}
		store, ok := ref.(*ssa.Store)
		if !ok || store.Val != param || field != nil {
			return nil
		}
		field, ok = store.Addr.(*ssa.FieldAddr)
		if !ok || field.X != obj {
			return nil
		}
	}
	if field == nil {
		return nil
	}
	for _, ref := range *obj.Referrers() {
		switch r := ref.(type) {
		case *ssa.DebugRef, *ssa.Return:
		case *ssa.FieldAddr:
			if r.Field == field.Field && r != field {
				return nil
			}
		default:
			return nil
		}
	}
	for _, use := range *field.Referrers() {
		switch u := use.(type) {
		case *ssa.DebugRef:
		case *ssa.Store:
			if u.Val != param {
				return nil
			}
		default:
			return nil
		}
	}
	return field
}

// Reject reassignment, taking the address, and passing the callback
// elsewhere. A direct call supplies a precise frame for the parameters.
func fieldCalls(addr *ssa.FieldAddr) ([]*ssa.Call, bool) {
	var calls []*ssa.Call
	for _, r := range *addr.Referrers() {
		if _, ok := r.(*ssa.DebugRef); ok {
			continue
		}
		load, ok := r.(*ssa.UnOp)
		if !ok || load.Op != token.MUL {
			return nil, false
		}
		for _, ref := range *load.Referrers() {
			if _, ok := ref.(*ssa.DebugRef); ok {
				continue
			}
			call, ok := ref.(*ssa.Call)
			if !ok || call.Call.Value != load {
				return nil, false
			}
			calls = append(calls, call)
		}
	}
	return calls, true
}

// Constructor callbacks move in two directions. First follow the closure
// into the field of a fresh, returned pointer. Then follow only that
// receiver (including its captures) until the field is called. Binding by
// field name or function signature alone would mix unrelated instances.
func (s *sliceFlow) storedCallback(site *ssa.Call, arg ssa.Value, env *frame, target node) []*frame {
	field := callbackField(site, arg)
	if field == nil {
		return nil
	}
	cl := target.v.(*ssa.MakeClosure)
	fn := cl.Fn.(*ssa.Function)
	var frames []*frame
	var edges []node
	seen := map[node]bool{}
	var follow func(node, int) bool
	follow = func(n node, depth int) bool {
		if seen[n] {
			return true
		}
		seen[n] = true
		s.steps++
		if depth > 48 || s.steps > flowBudget || n.v.Referrers() == nil {
			return false
		}
		for _, use := range *n.v.Referrers() {
			switch u := use.(type) {
			case *ssa.DebugRef:
			case *ssa.FieldAddr:
				if u.Field != field.Field {
					continue
				}
				calls, ok := fieldCalls(u)
				if !ok {
					return false
				}
				for _, call := range calls {
					cf := s.enter(fn, call, n.f)
					cf.captured, cf.bindings = target.f, cl.Bindings
					frames = append(frames, cf)
				}
			case *ssa.Store:
				if u.Addr == n.v {
					// The only permissible destination is the local
					// cell holding the pointer, never the object itself.
					if _, ok := n.v.(*ssa.Alloc); !ok {
						return false
					}
					continue
				}
				if _, ok := u.Addr.(*ssa.Alloc); !ok || !follow(node{u.Addr, n.f}, depth+1) {
					return false
				}
			case *ssa.UnOp:
				if u.Op != token.MUL || capturedDefinition(u, n.f).v == nil || !follow(node{u, n.f}, depth+1) {
					return false
				}
			case *ssa.MakeClosure:
				for j, b := range u.Bindings {
					if b != n.v {
						continue
					}
					children := s.invocations(u, n.f)
					if len(children) == 0 {
						return false
					}
					for _, cf := range children {
						if !follow(node{cf.fn.FreeVars[j], cf}, depth+1) {
							return false
						}
					}
				}
			case *ssa.Call:
				callee := u.Call.StaticCallee()
				if callee == nil || len(callee.Blocks) == 0 {
					return false
				}
				for j, v := range u.Call.Args {
					if v != n.v {
						continue
					}
					if j >= len(callee.Params) {
						return false
					}
					recursive := false
					for p := n.f; p != nil; p = p.parent {
						if p.fn == callee {
							recursive = true
							break
						}
					}
					if recursive {
						// Retain the inputs at the back edge. The next
						// iteration calls the same field on the same object.
						for _, a := range u.Call.Args {
							if a != n.v {
								edges = append(edges, node{a, n.f})
							}
						}
						continue
					}
					if !follow(node{callee.Params[j], s.enter(callee, u, n.f)}, depth+1) {
						return false
					}
				}
			default:
				return false
			}
		}
		return true
	}
	if !follow(node{site, env}, 0) || len(frames) == 0 {
		return nil
	}
	s.sources[site.Call.StaticCallee().String()+" callback "+fn.String()] = true
	if s.callbacks == nil {
		s.callbacks = make(map[node]*ssa.Function)
	}
	for _, cf := range frames {
		cf.edges = edges
		cf.stored = true
		s.callbacks[node{cf.site.Common().Value, cf.parent}] = fn
	}
	return frames
}

func syncCallback(call *ssa.Call, cl *ssa.MakeClosure) bool {
	fn := call.Call.StaticCallee()
	if fn == nil || len(call.Call.Args) != 2 || call.Call.Args[1] != cl {
		return false
	}
	return fn.String() == "(*sync.WaitGroup).Go" || fn.String() == "(*sync.Once).Do"
}

// The Go type checker supplies import paths and diagnostics from the
// checked package. Bind both callbacks to the matching Config.Check
// invocation, keeping its input syntax and package identity.
func typeCheckCallbacks(store *ssa.Store, env *frame, target node) []*frame {
	field, ok := store.Addr.(*ssa.FieldAddr)
	if !ok || field.X.Type().String() != "*go/types.Config" {
		return nil
	}
	conf, ok := field.X.(*ssa.Alloc)
	if !ok {
		return nil
	}
	cl := target.v.(*ssa.MakeClosure)
	fn := cl.Fn.(*ssa.Function)
	var frames []*frame
	for _, use := range *conf.Referrers() {
		call, ok := use.(*ssa.Call)
		if !ok || call.Call.StaticCallee() == nil || call.Call.StaticCallee().String() != "(*go/types.Config).Check" || !dominatesInstruction(store, call) {
			continue
		}
		frames = append(frames, &frame{fn: fn, site: call, parent: env, captured: target.f, bindings: cl.Bindings, callback: call.Call.Args})
	}
	return frames
}
