//go:build go1.27

package explain

import (
	"fmt"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"golang.org/x/tools/go/ssa"
)

// A recursive result can refer back to the same result slot. Its operands
// still have to be sliced at the back edge (including the transformed
// arguments). Only close cycles where a different invocation cannot change
// the target or write through a shared cell.
func recursiveValue(fn *ssa.Function, seen map[*ssa.Function]bool) bool {
	if seen[fn] {
		return true
	}
	if len(seen) >= 128 {
		return false
	}
	seen[fn] = true
	if len(fn.FreeVars) > 0 || len(fn.Blocks) == 0 {
		return false
	}
	for _, p := range fn.Params {
		t := p.Type().Underlying()
		if sl, ok := t.(*types.Slice); ok {
			t = sl.Elem().Underlying()
		}
		if _, ok := t.(*types.Basic); !ok {
			return false
		}
	}
	for _, b := range fn.Blocks {
		for _, instr := range b.Instrs {
			switch i := instr.(type) {
			case *ssa.Store, *ssa.MapUpdate, *ssa.Go, *ssa.Defer, *ssa.Send, *ssa.Select, *ssa.MakeClosure, *ssa.Panic:
				return false
			case *ssa.UnOp:
				if i.Op == token.ARROW {
					return false
				}
			case *ssa.Call:
				if b, ok := i.Call.Value.(*ssa.Builtin); ok {
					switch b.Name() {
					case "len", "cap", "min", "max":
						continue
					}
					return false
				}
				callee := i.Call.StaticCallee()
				if callee == nil {
					return false
				}
				switch callee.String() {
				case "path.Match", "path/filepath.Match", "strings.HasPrefix", "strings.HasSuffix", "strings.Contains":
					continue
				}
				if !recursiveValue(callee, seen) {
					return false
				}
			case *ssa.DebugRef:
				continue
			}
			for _, v := range instr.Operands(nil) {
				if _, ok := (*v).(*ssa.Global); ok {
					return false
				}
			}
		}
	}
	return true
}

// A struct literal can pass through a temporary before reaching its
// local variable. Track copies of the same field, not other instances
// of the struct. A second assignment or an escape loses the binding.
func storedAliases(store *ssa.Store) ([]ssa.Value, bool) {
	cell, field := store.Addr, -1
	if addr, ok := cell.(*ssa.FieldAddr); ok {
		cell, field = addr.X, addr.Field
	}
	var loads []ssa.Value
	var follow func(ssa.Value, int, *ssa.Store, int) bool
	follow = func(cell ssa.Value, field int, init *ssa.Store, depth int) bool {
		if depth > 32 || cell.Referrers() == nil {
			return false
		}
		for use := range uses(cell) {
			if use == init {
				continue
			}
			if addr, ok := use.(*ssa.FieldAddr); ok && field >= 0 {
				if addr.Field == field && !follow(addr, -1, init, depth+1) {
					return false
				}
				continue
			}
			load, ok := use.(*ssa.UnOp)
			if !ok || load.Op != token.MUL || !dominatesInstruction(init, load) {
				return false
			}
			if field < 0 {
				loads = append(loads, load)
				continue
			}
			for ref := range uses(load) {
				switch r := ref.(type) {
				case *ssa.Store:
					if _, local := r.Addr.(*ssa.Alloc); !local || !follow(r.Addr, field, r, depth+1) {
						return false
					}
				case *ssa.Field:
					if r.Field == field {
						loads = append(loads, r)
					}
				default:
					return false
				}
			}
		}
		return true
	}
	_, local := cell.(*ssa.Alloc)
	ok := local && follow(cell, field, store, 0)
	return loads, ok
}

// An address-taken struct is often assembled using independent field
// stores before it is passed by value. Only project through such a snapshot
// when no other use can overwrite the selected field or leak its address.
func storedField(ptr ssa.Value, field int, load *ssa.UnOp, f *frame) node {
	// A value parameter may be copied into a local cell so that *other*
	// fields can be reassigned. Follow the same projection through copies.
	for range 32 {
		a, ok := ptr.(*ssa.Alloc)
		if !ok {
			return node{}
		}
		var store, whole *ssa.Store
		for use := range uses(a) {
			switch i := use.(type) {
			case *ssa.UnOp:
				if i.Op != token.MUL {
					return node{}
				}
			case *ssa.Store:
				if whole != nil || i.Addr != ptr {
					return node{}
				}
				whole = i
			case *ssa.FieldAddr:
				if i.Field != field {
					continue
				}
				for ref := range uses(i) {
					switch r := ref.(type) {
					case *ssa.UnOp:
						if r.Op != token.MUL {
							return node{}
						}
					case *ssa.Store:
						if store != nil || r.Addr != i {
							return node{}
						}
						store = r
					default:
						return node{}
					}
				}
			default:
				return node{}
			}
		}
		if store != nil {
			if whole != nil {
				return node{}
			}
			return node{dominatingStore(store, load), f}
		}
		source := node{dominatingStore(whole, load), f}.resolve()
		next, ok := source.v.(*ssa.UnOp)
		if !ok || next.Op != token.MUL {
			return node{}
		}
		ptr, load, f = next.X, next, source.f
	}
	return node{}
}

func dominatingStore(store *ssa.Store, load *ssa.UnOp) ssa.Value {
	if store != nil && dominatesInstruction(store, load) {
		return store.Val
	}
	return nil
}

func dominatesInstruction(store, load ssa.Instruction) bool {
	if !store.Block().Dominates(load.Block()) {
		return false
	}
	if store.Block() == load.Block() {
		list := store.Block().Instrs
		if slices.Index(list, ssa.Instruction(store)) >= slices.Index(list, ssa.Instruction(load)) {
			return false
		}
	}
	return true
}

// Resolve only exact projections. A failed projection falls back to the
// ordinary may-dependency walk, including all stores through aliases.
func projection(n node) node {
	for range 32 {
		n = n.resolve()
		switch x := n.v.(type) {
		case *ssa.ChangeInterface:
			n.v = x.X
		case *ssa.Field:
			base := node{x.X, n.f}.resolve()
			load, ok := base.v.(*ssa.UnOp)
			if !ok || load.Op != token.MUL {
				return n
			}
			val := storedField(load.X, x.Field, load, base.f)
			if val.v == nil {
				return n
			}
			n = val
		case *ssa.UnOp:
			if x.Op != token.MUL {
				return n
			}
			if origin := capturedDefinition(x, n.f); origin.v != nil {
				n = origin
				continue
			}
			v := singleDefinition(x.X, x)
			if addr, ok := x.X.(*ssa.FieldAddr); ok {
				if origin := storedField(addr.X, addr.Field, x, n.f); origin.v != nil {
					n = origin
					continue
				}
			}
			if v == nil {
				return n
			}
			n.v = v
		default:
			return n
		}
	}
	return n
}

// Track writes to local builders even when a writer is boxed as io.Writer.
// A formatted write carries the format and variadic arguments into later
// String/Bytes/Len reads. Unknown methods still escape to the ordinary
// opaque-call check.
func (s *sliceFlow) bufferEffect(n node, call ssa.CallInstruction, fn *ssa.Function, path string, before func(ssa.Instruction) bool) (string, bool) {
	if fn == nil {
		return "", false
	}
	c := call.Common()
	if len(c.Args) > 0 && c.Args[0] != n.v {
		// Only the writer is changed by the formatting operation.
		switch fn.String() {
		case "fmt.Fprint", "fmt.Fprintln", "fmt.Fprintf", "io.WriteString":
			return "", true
		}
	}
	if len(c.Args) == 0 || c.Args[0] != n.v {
		return "", false
	}
	name := fn.String()
	if name == "encoding/gob.NewEncoder" {
		writer, ok := projection(n).v.(*ssa.MakeInterface)
		if !ok || writer.X.Type().String() != "*bytes.Buffer" {
			return "", false
		}
		enc, ok := call.(*ssa.Call)
		if !ok {
			return "", false
		}
		parts := []string{path, name}
		for use := range uses(enc) {
			if !before(use) {
				continue
			}
			write, ok := use.(*ssa.Call)
			if !ok || write.Call.StaticCallee() == nil || write.Call.StaticCallee().String() != "(*encoding/gob.Encoder).Encode" || write.Call.Args[0] != enc {
				return "", false
			}
			s.sources["(*encoding/gob.Encoder).Encode write"] = true
			parts = append(parts, instructionOrder(write), s.guards(write.Block(), n.f), s.value(node{write.Call.Args[1], n.f}))
		}
		return digest(parts...), true
	}
	if bufferSnapshot(name) || name == "(*bytes.Buffer).Bytes" {
		return "", true
	}
	switch name {
	case "fmt.Fprint", "fmt.Fprintln", "fmt.Fprintf", "io.WriteString":
		dest := projection(n)
		if box, ok := dest.v.(*ssa.MakeInterface); ok {
			dest = node{box.X, dest.f}.resolve()
		}
		switch dest.v.Type().String() {
		case "*strings.Builder", "*bytes.Buffer":
		default:
			return "", false
		}
	default:
		receiver, method, ok := strings.Cut(name, ").")
		if !ok || (receiver != "(*strings.Builder" && receiver != "(*bytes.Buffer") {
			return "", false
		}
		switch method {
		case "Write", "WriteString", "WriteRune", "WriteByte", "Grow", "Reset", "Truncate":
		default:
			return "", false
		}
	}
	parts := []string{path, name, s.guards(call.Block(), n.f)}
	for _, v := range c.Args[1:] {
		parts = append(parts, s.value(node{v, n.f}))
	}
	s.sources[name+" write"] = true
	return digest(parts...), true
}

// Reference lists group operations by alias, not execution order. Keep
// sinks in instruction order within an invocation so interleaving fmt and
// direct writes to the same buffer cannot collapse different tests.
func instructionOrder(i ssa.Instruction) string {
	return fmt.Sprintf("%d.%d", i.Block().Index, slices.Index(i.Block().Instrs, i))
}

// A later write cannot contribute to an earlier snapshot unless a control
// flow path returns to the load. Retain every predecessor (including the
// load block itself when it belongs to a loop).
func beforeRead(read ssa.Instruction) func(ssa.Instruction) bool {
	if read == nil {
		return func(ssa.Instruction) bool { return true }
	}
	block := read.Block()
	reachable := map[*ssa.BasicBlock]bool{}
	queue := slices.Clone(block.Preds)
	for len(queue) > 0 {
		b := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		if !reachable[b] {
			reachable[b] = true
			queue = append(queue, b.Preds...)
		}
	}
	return func(i ssa.Instruction) bool {
		if reachable[i.Block()] {
			return true
		}
		if i.Block() != block {
			return false
		}
		return slices.Index(block.Instrs, i) < slices.Index(block.Instrs, read)
	}
}

func bufferSnapshot(name string) bool {
	switch name {
	case "(*strings.Builder).Len", "(*strings.Builder).String", "(*strings.Builder).Cap",
		"(*bytes.Buffer).Len", "(*bytes.Buffer).String", "(*bytes.Buffer).Cap":
		return true
	}
	return false
}

// libraryEffect describes the state transferred by a library call. Only
// the destination may be changed. Source positions are kept in argument
// order, including optional decoder settings and callback inputs.
type libraryEffect struct {
	destination int
	writes      bool
}

// effectFor caches models by the resolved function, including generic
// instances. Keep ordering effects on sorted slices and data dependencies
// on the receiver of a stateful scanner.
func (a *flowIndex) effectFor(fn *ssa.Function) (libraryEffect, bool) {
	if fn == nil {
		return libraryEffect{}, false
	}
	if fn.Origin() != nil {
		fn = fn.Origin()
	}
	if effect, ok := a.effects[fn]; ok {
		return effect, true
	}
	var effect libraryEffect
	switch fn.String() {
	case "(*go/types.Config).Check":
		effect = libraryEffect{4, true}
	case "(*encoding/json.Decoder).Decode", "encoding/json/v2.Unmarshal", "encoding/json.Unmarshal", "encoding/json/v2.UnmarshalDecode":
		effect = libraryEffect{1, true}
	case "(*sync.Mutex).Lock", "(*sync.Mutex).Unlock", "(*sync.RWMutex).Lock", "(*sync.RWMutex).Unlock", "(*sync.RWMutex).RLock", "(*sync.RWMutex).RUnlock":
		// Synchronisation affects the lock itself. Retain the operation
		// and guard. Conflicting writes to protected data remain separate.
		effect = libraryEffect{0, true}
	case "(*go/scanner.Scanner).Init", "slices.Sort", "slices.Reverse", "sort.Ints", "sort.Strings", "sort.Float64s":
		effect = libraryEffect{0, true}
	case "(*go/scanner.Scanner).Scan":
		// Scan advances the cursor. Retain the position of each scan.
		effect = libraryEffect{0, true}
	// These operations inspect their container arguments.
	case "fmt.Errorf", "fmt.Sprintf", "encoding/json.Marshal", "encoding/json/v2.Marshal", "slices.Concat", "slices.Values", "strings.Join", "strings.NewReader", "bytes.Equal", "bytes.Compare", "bytes.Contains",
		"slices.Equal", "slices.EqualFunc", "slices.Contains", "slices.Index", "slices.Clone",
		"maps.Equal", "maps.EqualFunc", "maps.Clone", "reflect.DeepEqual",
		"path/filepath.Join", "path.Join", "os.ReadFile", "os.WriteFile",
		"(*testing.common).Fatal", "(*testing.common).Fatalf", "(*testing.common).Error", "(*testing.common).Errorf", "encoding/hex.EncodeToString", "bytes.HasPrefix", "bytes.HasSuffix":
	case "os/exec.Command", "os/exec.CommandContext":
		// Constructor copies argument strings. The command's external
		// execution and its output are still opaque.
	default:
		return effect, false
	}
	a.effects[fn] = effect
	return effect, true
}

func (s *sliceFlow) libraryWrite(n node, r ssa.CallInstruction, fn *ssa.Function, path string) (string, bool) {
	if assertionOperand(fn, r.Common().Args, n.v) {
		return "", true
	}
	e, ok := s.effectFor(fn)
	name := ""
	if b, builtin := r.Common().Value.(*ssa.Builtin); builtin {
		switch b.Name() {
		case "append", "copy", "delete", "clear":
			e, ok = libraryEffect{0, true}, true
			name = b.Name()
		}
	} else if fn != nil {
		name = fn.String()
	}
	if !ok {
		return "", false
	}
	args := r.Common().Args
	if !e.writes {
		return "", true
	}
	if len(args) <= e.destination {
		return "", false
	}
	if args[e.destination] != n.v {
		return "", true
	}
	parts := []string{path, name, instructionOrder(r), s.guards(r.Block(), n.f)}
	for i, arg := range args {
		if i != e.destination {
			parts = append(parts, s.value(node{arg, n.f}))
		}
	}
	s.sources[name+" write"] = true
	return digest(parts...), true
}

// Only the data operands of successful, non-callback Testify predicates
// are observations. Never exempt the testing object, ErrorAs destinations,
// custom comparators or suite methods.
func assertionOperand(fn *ssa.Function, args []ssa.Value, v ssa.Value) bool {
	if fn == nil || fn.Pkg == nil || fn.Signature.Recv() != nil || len(args) < 2 || args[0] == v {
		return false
	}
	switch fn.Pkg.Pkg.Path() {
	case "github.com/stretchr/testify/assert", "github.com/stretchr/testify/require":
	default:
		return false
	}
	test, ok := args[0].(*ssa.MakeInterface)
	if !ok || test.X.Type().String() != "*testing.T" {
		return false
	}
	switch fn.Name() {
	case "Equal", "NotEqual", "Less", "LessOrEqual", "Greater", "GreaterOrEqual", "True", "False", "Nil", "NotNil", "NoError", "Error", "Len", "Empty", "NotEmpty":
		return slices.Contains(args[1:], v)
	}
	return false
}
