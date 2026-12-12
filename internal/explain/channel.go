//go:build go1.27

package explain

import (
	"go/types"
	"slices"

	"golang.org/x/tools/go/ssa"
)

// Only substitute a sent value for a receive when every use of a fresh
// channel is accounted for. A second writer, close, select, loop or escape
// makes the correspondence uncertain. Never rely on goroutine ordering.
func (s *sliceFlow) receive(read *ssa.UnOp, f *frame) (string, bool) {
	if beforeRead(read)(read) {
		return "", false
	}
	root := node{read.X, f}.resolve()
	channel, ok := root.v.(*ssa.MakeChan)
	if !ok || root.f != f {
		return "", false
	}
	typ, ok := channel.Type().Underlying().(*types.Chan)
	if !ok {
		return "", false
	}
	if t, ok := typ.Elem().Underlying().(*types.Basic); !ok || t.Kind() == types.UnsafePointer {
		return "", false
	}
	var send *ssa.Send
	var sender *frame
	var trace func(node, int) bool
	trace = func(n node, depth int) bool {
		if depth > 16 || n.v.Referrers() == nil {
			return false
		}
		for _, use := range *n.v.Referrers() {
			switch u := use.(type) {
			case *ssa.DebugRef:
			case *ssa.UnOp:
				if u != read || n.f != f {
					return false
				}
			case *ssa.Send:
				if u.Chan != n.v || send != nil || beforeRead(u)(u) {
					return false
				}
				send, sender = u, n.f
			case *ssa.ChangeType:
				if !trace(node{u, n.f}, depth+1) {
					return false
				}
			case ssa.CallInstruction:
				if _, deferred := u.(*ssa.Defer); deferred || beforeRead(u)(u) {
					return false
				}
				fn := u.Common().StaticCallee()
				if fn == nil || len(fn.Blocks) == 0 || len(fn.FreeVars) != 0 {
					return false
				}
				i := slices.Index(u.Common().Args, n.v)
				if i < 0 || i >= len(fn.Params) || slices.Contains(u.Common().Args[i+1:], n.v) {
					return false
				}
				if !trace(node{fn.Params[i], bind(fn, u, n.f)}, depth+1) {
					return false
				}
			default:
				return false
			}
		}
		return true
	}
	if !trace(root, 0) || send == nil {
		return "", false
	}
	s.sources[sender.fn.String()+" channel send"] = true
	return digest("receive", s.value(node{send.X, sender}), s.guards(send.Block(), sender)), true
}

// A joined fan-in has a different contract from a point-to-point send.
// The first result can be any worker's value, or the zero value if no
// worker sent. Preserve the producer, its guard, the iteration and the
// zero alternative. Do not infer which worker ran first.
func (s *sliceFlow) joinedReceive(read *ssa.UnOp, f *frame) (string, bool) {
	load, ok := read.X.(*ssa.UnOp)
	if !ok || beforeRead(read)(read) {
		return "", false
	}
	cell, ok := load.X.(*ssa.Alloc)
	if !ok {
		return "", false
	}
	channel, ok := capturedDefinition(load, f).v.(*ssa.MakeChan)
	if !ok {
		return "", false
	}
	for _, use := range *channel.Referrers() {
		switch i := use.(type) {
		case *ssa.DebugRef:
		case *ssa.Store:
			if i.Addr != cell {
				return "", false
			}
		default:
			return "", false
		}
	}
	var closeCall, launch, wait *ssa.Call
	var producer *ssa.MakeClosure
	var send *ssa.Send
	for _, use := range *cell.Referrers() {
		switch i := use.(type) {
		case *ssa.DebugRef, *ssa.Store:
		case *ssa.UnOp:
			for _, ref := range *i.Referrers() {
				if _, ok := ref.(*ssa.DebugRef); ok || ref == read {
					continue
				}
				call, ok := ref.(*ssa.Call)
				if !ok || closeCall != nil {
					return "", false
				}
				b, ok := call.Call.Value.(*ssa.Builtin)
				if !ok || b.Name() != "close" {
					return "", false
				}
				closeCall = call
			}
		case *ssa.MakeClosure:
			if producer != nil {
				return "", false
			}
			producer = i
			for _, ref := range *i.Referrers() {
				if _, ok := ref.(*ssa.DebugRef); ok {
					continue
				}
				call, ok := ref.(*ssa.Call)
				if !ok || launch != nil || call.Call.StaticCallee() == nil || call.Call.StaticCallee().String() != "(*sync.WaitGroup).Go" {
					return "", false
				}
				launch = call
			}
			for j, v := range i.Bindings {
				if v != cell {
					continue
				}
				for _, ref := range *i.Fn.(*ssa.Function).FreeVars[j].Referrers() {
					if _, ok := ref.(*ssa.DebugRef); ok {
						continue
					}
					r, ok := ref.(*ssa.UnOp)
					if !ok {
						return "", false
					}
					for _, u := range *r.Referrers() {
						if _, ok := u.(*ssa.DebugRef); ok {
							continue
						}
						w, ok := u.(*ssa.Send)
						if !ok || w.Chan != r || send != nil || beforeRead(w)(w) {
							return "", false
						}
						send = w
					}
				}
			}
		default:
			return "", false
		}
	}
	if send == nil || launch == nil || closeCall == nil || !dominatesInstruction(closeCall, read) {
		return "", false
	}
	group, ok := launch.Call.Args[0].(*ssa.Alloc)
	if !ok {
		return "", false
	}
	for _, use := range *group.Referrers() {
		if _, ok := use.(*ssa.DebugRef); ok || use == launch {
			continue
		}
		w, ok := use.(*ssa.Call)
		if !ok || wait != nil || w.Call.StaticCallee() == nil || w.Call.StaticCallee().String() != "(*sync.WaitGroup).Wait" {
			return "", false
		}
		wait = w
	}
	if wait == nil || !dominatesInstruction(wait, closeCall) || !beforeRead(wait)(launch) || beforeRead(launch)(wait) {
		return "", false
	}
	cf := &frame{fn: send.Parent(), parent: f, captured: f, bindings: producer.Bindings}
	s.sources[cf.fn.String()+" joined channel send or zero"] = true
	return digest("joined receive or zero", read.Type().String(), s.value(node{channel.Size, f}), s.guards(launch.Block(), f), s.value(node{send.X, cf}), s.guards(send.Block(), cf)), true
}
