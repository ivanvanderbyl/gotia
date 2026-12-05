//go:build go1.27

package facts

import (
	"go/types"
	"slices"
	"strconv"
	"strings"
)

// sigWriter prints a type so that identical types print identically, which
// types.TypeString does not promise once aliases are involved. Anything it
// cannot print canonically sets generic, and the caller then falls back to
// matching on name and arity alone.
type sigWriter struct {
	sb      *strings.Builder
	generic bool
	depth   int
}

func (w *sigWriter) tuple(t *types.Tuple, variadic bool) {
	w.sb.WriteByte('(')
	for i := range t.Len() {
		if i > 0 {
			w.sb.WriteByte(',')
		}
		if variadic && i == t.Len()-1 {
			w.sb.WriteString("...")
		}
		w.typ(t.At(i).Type())
	}
	w.sb.WriteByte(')')
}

func (w *sigWriter) typ(t types.Type) {
	w.depth++
	defer func() { w.depth-- }()
	if w.depth > 50 {
		w.generic = true
		return
	}
	switch t := types.Unalias(t).(type) {
	case *types.Basic:
		if t.Kind() == types.UnsafePointer {
			w.sb.WriteString("unsafe.Pointer")
			return
		}
		w.sb.WriteString(types.Typ[t.Kind()].Name())
	case *types.Named:
		obj := t.Obj()
		switch {
		case obj.Pkg() == nil:
			w.sb.WriteString(obj.Name()) // error, comparable, any
		case obj.Parent() != obj.Pkg().Scope():
			w.generic = true // declared inside a function
		default:
			w.sb.WriteString(obj.Pkg().Path())
			w.sb.WriteByte('.')
			w.sb.WriteString(obj.Name())
		}
		if t.TypeArgs().Len() > 0 {
			w.sb.WriteByte('[')
			for i := range t.TypeArgs().Len() {
				if i > 0 {
					w.sb.WriteByte(',')
				}
				w.typ(t.TypeArgs().At(i))
			}
			w.sb.WriteByte(']')
		}
	case *types.Pointer:
		w.sb.WriteByte('*')
		w.typ(t.Elem())
	case *types.Slice:
		w.sb.WriteString("[]")
		w.typ(t.Elem())
	case *types.Array:
		w.sb.WriteByte('[')
		w.sb.WriteString(strconv.FormatInt(t.Len(), 10))
		w.sb.WriteByte(']')
		w.typ(t.Elem())
	case *types.Map:
		w.sb.WriteString("map[")
		w.typ(t.Key())
		w.sb.WriteByte(']')
		w.typ(t.Elem())
	case *types.Chan:
		switch t.Dir() {
		case types.SendOnly:
			w.sb.WriteString("chan<- ")
		case types.RecvOnly:
			w.sb.WriteString("<-chan ")
		default:
			w.sb.WriteString("chan ")
		}
		w.sb.WriteByte('(')
		w.typ(t.Elem())
		w.sb.WriteByte(')')
	case *types.Signature:
		if t.TypeParams().Len() > 0 {
			w.generic = true
		}
		w.sb.WriteString("func")
		w.tuple(t.Params(), t.Variadic())
		w.tuple(t.Results(), false)
	case *types.Struct:
		w.sb.WriteString("struct{")
		for i := range t.NumFields() {
			f := t.Field(i)
			if f.Embedded() {
				w.sb.WriteByte('^')
			}
			if !f.Exported() && f.Pkg() != nil {
				w.sb.WriteString(f.Pkg().Path())
				w.sb.WriteByte('.')
			}
			w.sb.WriteString(f.Name())
			w.sb.WriteByte(' ')
			w.typ(f.Type())
			if tag := t.Tag(i); tag != "" {
				w.sb.WriteString(strconv.Quote(tag))
			}
			w.sb.WriteByte(';')
		}
		w.sb.WriteByte('}')
	case *types.Interface:
		if t.NumEmbeddeds() > 0 && !t.IsMethodSet() {
			w.generic = true // a constraint with a type set
		}
		var methods []string
		for m := range t.Methods() {
			var sb strings.Builder
			sub := sigWriter{sb: &sb, depth: w.depth}
			if !m.Exported() && m.Pkg() != nil {
				sb.WriteString(m.Pkg().Path())
				sb.WriteByte('.')
			}
			sb.WriteString(m.Name())
			sig := m.Signature()
			sub.tuple(sig.Params(), sig.Variadic())
			sub.tuple(sig.Results(), false)
			w.generic = w.generic || sub.generic
			methods = append(methods, sb.String())
		}
		slices.Sort(methods)
		w.sb.WriteString("interface{")
		w.sb.WriteString(strings.Join(methods, ";"))
		w.sb.WriteByte('}')
	case *types.Tuple:
		w.tuple(t, false)
	default: // type parameters, unions
		w.generic = true
	}
}
