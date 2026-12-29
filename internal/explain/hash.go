//go:build go1.27

package explain

import (
	"fmt"

	"golang.org/x/tools/go/ssa"
)

// Only a concrete, known constructor establishes the hash.Hash contract.
// Follow the object forward from creation, including writer conversions,
// captured cells, and helper parameters, to account for preceding writes.
// An unknown escape invalidates the snapshot.
func (s *sliceFlow) hashSnapshot(read *ssa.Call, f *frame, slot int) (string, bool) {
	c := read.Common()
	if c.Method.Name() != "Sum" || len(c.Args) != 1 {
		return "", false
	}
	root := projection(node{c.Value, f})
	ctor, ok := root.v.(*ssa.Call)
	if !ok || ctor.Call.StaticCallee() == nil {
		return "", false
	}
	name := ctor.Call.StaticCallee().String()
	switch name {
	case "crypto/sha256.New", "crypto/sha256.New224", "crypto/sha512.New", "crypto/sha512.New384", "crypto/sha512.New512_224", "crypto/sha512.New512_256", "hash/fnv.New32", "hash/fnv.New32a", "hash/fnv.New64", "hash/fnv.New64a":
	default:
		return "", false
	}
	cuts := map[*frame]ssa.Instruction{f: read}
	for parent := f; parent != root.f; parent = parent.parent {
		if parent == nil || parent.site == nil {
			return "", false
		}
		cuts[parent.parent] = parent.site
	}
	parts := []string{name, "Sum", fmt.Sprint(slot), s.value(node{c.Args[0], f})}
	seen := map[node]bool{}
	var walk func(node, string, int) bool
	walk = func(n node, path string, depth int) bool {
		if seen[n] {
			return true
		}
		seen[n] = true
		s.steps++
		if depth > 48 || s.steps > flowBudget || n.v.Referrers() == nil {
			return false
		}
		cut := cuts[n.f]
		before := beforeRead(cut)
		next := func(v ssa.Value) bool { return walk(node{v, n.f}, path, depth+1) }
		for ref := range uses(n.v) {
			if ref != cut && !before(ref) {
				continue
			}
			switch u := ref.(type) {
			case *ssa.ChangeInterface:
				if !next(u) {
					return false
				}
			case *ssa.Store:
				if u.Addr == n.v && u.Val == ctor {
					continue
				}
				if _, ok := u.Addr.(*ssa.Alloc); !ok || u.Val != n.v || !next(u.Addr) {
					return false
				}
			case *ssa.UnOp:
				if capturedDefinition(u, n.f).v != ctor || !next(u) {
					return false
				}
			case *ssa.MakeClosure:
				frames := s.invocations(u, n.f)
				if len(frames) == 0 {
					return false
				}
				for i, b := range u.Bindings {
					if b != n.v {
						continue
					}
					for _, cf := range frames {
						// Compare the forwarding call with the snapshot in the
						// enclosing function, not the callback's site in a helper.
						callPath := path
						outer := cf
						for ; outer != nil && outer.parent != n.f; outer = outer.parent {
							if outer.site == nil {
								return false
							}
							callPath = digest(callPath, instructionOrder(outer.site), s.guards(outer.site.Block(), outer.parent))
						}
						if outer == nil || outer.site == nil {
							return false
						}
						if !before(outer.site) {
							continue
						}
						callPath = digest(callPath, instructionOrder(outer.site), s.guards(outer.site.Block(), outer.parent))
						if !walk(node{cf.fn.FreeVars[i], cf}, callPath, depth+1) {
							return false
						}
					}
				}
			case *ssa.Call:
				cc := u.Common()
				method := ""
				args := cc.Args
				if cc.IsInvoke() && cc.Value == n.v {
					method = cc.Method.Name()
					switch method {
					case "Sum", "Size", "BlockSize":
						continue
					case "Write", "Reset":
					default:
						return false
					}
				} else if fn := cc.StaticCallee(); fn != nil {
					if len(fn.Blocks) > 0 {
						cf := s.enter(fn, u, n.f)
						for i, arg := range cc.Args {
							if arg == n.v && (i >= len(fn.Params) || !walk(node{fn.Params[i], cf}, digest(path, instructionOrder(u), s.guards(u.Block(), n.f)), depth+1)) {
								return false
							}
						}
						continue
					}
					method = fn.String()
					switch method {
					case "io.Copy":
						if args[0] != n.v || !freshReader(args[1], u) {
							return false
						}
						args = args[1:]
					case "fmt.Fprintf", "fmt.Fprint", "fmt.Fprintln", "io.WriteString":
						if len(args) == 0 || args[0] != n.v {
							return false
						}
						args = args[1:]
					default:
						return false
					}
				} else {
					return false
				}
				s.sources[name+" "+method+" write"] = true
				parts = append(parts, path, instructionOrder(u), method, s.guards(u.Block(), n.f))
				for _, arg := range args {
					parts = append(parts, s.value(node{arg, n.f}))
				}
			default:
				return false
			}
		}
		return true
	}
	if !walk(root, "", 0) {
		return "", false
	}
	s.sources[name+" Sum snapshot"] = true
	return digest(parts...), true
}

// The initial string describes the copied bytes only for a fresh reader
// whose cursor and contents cannot have changed through another alias.
func freshReader(v ssa.Value, copyCall *ssa.Call) bool {
	box, ok := v.(*ssa.MakeInterface)
	if !ok {
		return false
	}
	src, ok := box.X.(*ssa.Call)
	if !ok || src.Call.StaticCallee() == nil {
		return false
	}
	switch src.Call.StaticCallee().String() {
	case "bytes.NewBufferString", "strings.NewReader":
	default:
		return false
	}
	for use := range uses(src) {
		if use != box {
			return false
		}
	}
	for use := range uses(box) {
		if use != copyCall {
			return false
		}
	}
	return true
}
