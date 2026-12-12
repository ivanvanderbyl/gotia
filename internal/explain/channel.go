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
